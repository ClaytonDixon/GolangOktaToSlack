package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
)

// Configuration struct holds all environment specific settings
type Config struct {
	OktaDomain      string
	OktaAPIToken    string
	SlackWebhookURL string
	CheckInterval   time.Duration
	LockoutDuration time.Duration
}

// OktaUser represents the user data we get from Okta API
type OktaUser struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Profile struct {
		Login     string `json:"login"`
		Email     string `json:"email"`
		FirstName string `json:"firstName"`
		LastName  string `json:"lastName"`
	} `json:"profile"`
	StatusChanged time.Time `json:"statusChanged"`
}

// SlackMessage represents the payload sent to Slack
type SlackMessage struct {
	Text   string       `json:"text,omitempty"`
	Blocks []SlackBlock `json:"blocks,omitempty"`
}

type SlackBlock struct {
	Type string         `json:"type"`
	Text *SlackTextItem `json:"text,omitempty"`
}

type SlackTextItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// LambdaEvent represents the event structure from EventBridge
type LambdaEvent struct {
	Source     string `json:"source"`
	DetailType string `json:"detail-type"`
}

func loadConfig() (*Config, error) {
	oktaDomain := os.Getenv("OKTA_DOMAIN")
	oktaAPIToken := os.Getenv("OKTA_API_TOKEN")
	slackWebhook := os.Getenv("SLACK_WEBHOOK_URL")

	if oktaDomain == "" || oktaAPIToken == "" || slackWebhook == "" {
		return nil, fmt.Errorf("missing required environment variables")
	}

	// Parse lockout duration from environment variable (default: 15 minutes)
	lockoutDurationStr := os.Getenv("LOCKOUT_DURATION_MINUTES")
	lockoutDuration := 15 * time.Minute
	if lockoutDurationStr != "" {
		var minutes int
		if _, err := fmt.Sscanf(lockoutDurationStr, "%d", &minutes); err == nil {
			lockoutDuration = time.Duration(minutes) * time.Minute
		}
	}

	// Parse check interval from environment variable (default: 5 minutes)
	checkIntervalStr := os.Getenv("CHECK_INTERVAL_MINUTES")
	checkInterval := 5 * time.Minute
	if checkIntervalStr != "" {
		var minutes int
		if _, err := fmt.Sscanf(checkIntervalStr, "%d", &minutes); err == nil {
			checkInterval = time.Duration(minutes) * time.Minute
		}
	}

	return &Config{
		OktaDomain:      oktaDomain,
		OktaAPIToken:    oktaAPIToken,
		SlackWebhookURL: slackWebhook,
		CheckInterval:   checkInterval,
		LockoutDuration: lockoutDuration,
	}, nil
}

// getLockedUsers retrieves all locked out users from Okta
func getLockedUsers(config *Config) ([]OktaUser, error) {
	filter := `status eq "LOCKED_OUT"`
	url := fmt.Sprintf("https://%s/api/v1/users?filter=%s&limit=200", config.OktaDomain, url.QueryEscape(filter))

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("SSWS %s", config.OktaAPIToken))

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error making request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("okta API returned status %d: %s", resp.StatusCode, string(body))
	}

	var users []OktaUser
	if err := json.NewDecoder(resp.Body).Decode(&users); err != nil {
		return nil, fmt.Errorf("error decoding response: %w", err)
	}

	return users, nil
}

// filterRecentLockouts filters users who have been locked out for at least the specified duration
// but less than 2x the check interval to avoid duplicate notifications
func filterRecentLockouts(users []OktaUser, lockoutDuration time.Duration, checkInterval time.Duration) []OktaUser {
	var filtered []OktaUser
	now := time.Now()

	// Create a notification window to prevent duplicates
	// If check runs every 5 min, notify users locked between 15-20 min
	notificationWindow := checkInterval + (2 * time.Minute) // Add 2 min buffer

	for _, user := range users {
		timeSinceLockout := now.Sub(user.StatusChanged)

		// Include users who have been locked out for at least the specified duration
		// but not longer than lockoutDuration + notificationWindow (to prevent repeat notifications)
		if timeSinceLockout >= lockoutDuration && timeSinceLockout < lockoutDuration+notificationWindow {
			filtered = append(filtered, user)
		}
	}

	return filtered
}

// sendSlackNotification sends a formatted notification to Slack
func sendSlackNotification(config *Config, users []OktaUser) error {
	if len(users) == 0 {
		return nil
	}

	// Build the message text
	var messageText string
	if len(users) == 1 {
		messageText = "*User Account Locked Out*"
	} else {
		messageText = fmt.Sprintf("*%d User Accounts Locked Out*", len(users))
	}

	// Create blocks for each user
	blocks := []SlackBlock{
		{
			Type: "header",
			Text: &SlackTextItem{
				Type: "plain_text",
				Text: messageText,
			},
		},
	}

	for _, user := range users {
		timeSinceLockout := time.Since(user.StatusChanged)
		userText := fmt.Sprintf("*User:* %s %s (%s)\n*Email:* %s\n*Locked for:* %s\n*Locked since:* %s",
			user.Profile.FirstName,
			user.Profile.LastName,
			user.Profile.Login,
			user.Profile.Email,
			formatDuration(timeSinceLockout),
			user.StatusChanged.Format("2006-01-02 15:04:05 MST"),
		)

		blocks = append(blocks, SlackBlock{
			Type: "section",
			Text: &SlackTextItem{
				Type: "mrkdwn",
				Text: userText,
			},
		})
	}

	message := SlackMessage{
		Text:   messageText, // Fallback text for notification
		Blocks: blocks,
	}

	payload, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("error marshalling slack message: %w", err)
	}

	resp, err := http.Post(config.SlackWebhookURL, "application/json", bytes.NewBuffer(payload))
	if err != nil {
		return fmt.Errorf("error sending slack notification: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("slack API returned status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// formatDuration formats a duration in a human readable string
func formatDuration(d time.Duration) string {
	hours := int(d.Hours())
	minutes := int(d.Minutes()) % 60

	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

// checkAndNotify performs a single check and sends notifications if needed
func checkAndNotify(config *Config) error {
	log.Println("Checking for locked out users...")

	users, err := getLockedUsers(config)
	if err != nil {
		return fmt.Errorf("error getting locked users: %w", err)
	}

	log.Printf("Found %d locked out user(s)", len(users))

	// Filter to only users locked for the specified duration
	recentLockOuts := filterRecentLockouts(users, config.LockoutDuration, config.CheckInterval)

	if len(recentLockOuts) > 0 {
		log.Printf("Found %d user(s) locked out for %s+", len(recentLockOuts), config.LockoutDuration)

		err = sendSlackNotification(config, recentLockOuts)
		if err != nil {
			return fmt.Errorf("error sending Slack notification: %w", err)
		}

		log.Printf("Successfully sent notification for %d user(s)", len(recentLockOuts))
	} else {
		log.Println("No users meet the notification criteria")
	}

	return nil
}

// Handler is the Lambda function handler
func Handler(event LambdaEvent) error {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	config, err := loadConfig()
	if err != nil {
		return fmt.Errorf("configuration error: %w\n\nRequired environment variables:\n"+
			"  OKTA_DOMAIN              - Your Okta domain (e.g., dev-12345.okta.com)\n"+
			"  OKTA_API_TOKEN           - Your Okta API token\n"+
			"  SLACK_WEBHOOK_URL        - Your Slack incoming webhook URL\n"+
			"  LOCKOUT_DURATION_MINUTES - Minutes before sending alert (default: 15)\n"+
			"  CHECK_INTERVAL_MINUTES   - How often Lambda runs (default: 5)", err)
	}

	log.Printf("Configuration loaded successfully")
	log.Printf("Okta Domain: %s", config.OktaDomain)
	log.Printf("Lockout Duration: %s", config.LockoutDuration)
	log.Printf("Check Interval: %s", config.CheckInterval)

	// Perform the check
	return checkAndNotify(config)
}

func main() {
	lambda.Start(Handler)
}
