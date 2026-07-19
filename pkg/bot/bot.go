package bot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"telegram-bot/pkg/ai"
	"telegram-bot/pkg/config"
	"telegram-bot/pkg/search"

	tb "gopkg.in/telebot.v3"
)

func ReactToMessage(token string, chatID int64, messageID int, emoji string) {
	apiURL := fmt.Sprintf("https://api.telegram.org/bot%s/setMessageReaction", token)

	type ReactionItem struct {
		Type  string `json:"type"`
		Emoji string `json:"emoji"`
	}
	type ReactPayload struct {
		ChatID    int64          `json:"chat_id"`
		MessageID int            `json:"message_id"`
		Reaction  []ReactionItem `json:"reaction"`
	}

	payload := ReactPayload{
		ChatID:    chatID,
		MessageID: messageID,
		Reaction: []ReactionItem{
			{Type: "emoji", Emoji: emoji},
		},
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		log.Printf("Error marshaling reaction payload: %v", err)
		return
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(apiURL, "application/json", bytes.NewBuffer(jsonData))
	if err != nil {
		log.Printf("Error sending reaction: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("Telegram reaction API returned non-OK status %d: %s", resp.StatusCode, string(body))
	}
}

// Download, compress, and encode a Telegram photo to base64
func getPhotoBase64(bot *tb.Bot, photo *tb.Photo) (string, string, error) {
	tmpFile, err := os.CreateTemp("", "tgphoto-*.jpg")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmpFile.Name()
	tmpFile.Close()
	defer os.Remove(tmpPath)

	err = bot.Download(&photo.File, tmpPath)
	if err != nil {
		return "", "", err
	}

	compressedFile, err := os.CreateTemp("", "tgphoto-compressed-*.jpg")
	if err != nil {
		return "", "", err
	}
	compressedPath := compressedFile.Name()
	compressedFile.Close()
	defer os.Remove(compressedPath)

	execCmd := "/usr/bin/convert"
	args := []string{tmpPath, "-resize", "1024x1024>", "-quality", "75", compressedPath}
	proc, err := os.StartProcess(execCmd, append([]string{execCmd}, args...), &os.ProcAttr{
		Files: []*os.File{nil, nil, os.Stderr},
	})
	if err != nil {
		log.Printf("ImageMagick start failed: %v, falling back to original image\n", err)
		compressedPath = tmpPath
	} else {
		state, err := proc.Wait()
		if err != nil || !state.Success() {
			log.Printf("ImageMagick conversion failed: %v, falling getPhotoBase64 fallback\n", err)
			compressedPath = tmpPath
		} else {
			log.Println("Image compressed successfully using ImageMagick")
		}
	}

	data, err := os.ReadFile(compressedPath)
	if err != nil {
		return "", "", err
	}

	mimeType := http.DetectContentType(data)
	base64Data := base64.StdEncoding.EncodeToString(data)
	return base64Data, mimeType, nil
}

func SetupDB() {
	ai.InitDB()
}

// Background scheduler daemon for cron reminders
func runRemindersDaemon(bot *tb.Bot) {
	ticker := time.NewTicker(10 * time.Second)
	go func() {
		for range ticker.C {
			dueTasks, err := ai.FetchDueTasks()
			if err != nil {
				continue
			}
			for _, task := range dueTasks {
				log.Printf("[Cron Reminder] Triggering task ID %d for chat %d\n", task.ID, task.ChatID)

				alertMsg := fmt.Sprintf("⏰ <b>REMINDER ALERT</b>\n\n%s", task.Message)

				var opts []interface{}
				if task.ThreadID != 0 {
					opts = append(opts, &tb.SendOptions{
						ThreadID:  task.ThreadID,
						ParseMode: tb.ModeHTML,
					})
				} else {
					opts = append(opts, &tb.SendOptions{
						ParseMode: tb.ModeHTML,
					})
				}

				recipient := tb.ChatID(task.ChatID)
				_, sendErr := bot.Send(recipient, alertMsg, opts...)
				if sendErr != nil {
					log.Printf("[Cron Reminder] Failed to send alert with HTML: %v. Retrying in plain text...\n", sendErr)
					var fallbackOpts []interface{}
					if task.ThreadID != 0 {
						fallbackOpts = append(fallbackOpts, &tb.SendOptions{
							ThreadID: task.ThreadID,
						})
					}
					_, sendErr = bot.Send(recipient, stripHTML(alertMsg), fallbackOpts...)
				}
				if sendErr == nil {
					_ = ai.MarkTaskCompleted(task.ID)
					log.Printf("[Cron Reminder] Task ID %d completed and sent successfully.\n", task.ID)
				} else {
					log.Printf("[Cron Reminder] Failed to send alert: %v\n", sendErr)
				}
			}
		}
	}()
}

// AddToVectorIndex sends the message context to our local Python TurboVec service in background
func AddToVectorIndex(dbID int64, text string) {
	go func() {
		apiURL := "http://127.0.0.1:8417/add"
		payload := map[string]string{
			"id":   strconv.FormatInt(dbID, 10),
			"text": text,
		}
		jsonData, err := json.Marshal(payload)
		if err != nil {
			return
		}
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Post(apiURL, "application/json", bytes.NewBuffer(jsonData))
		if err == nil {
			resp.Body.Close()
		}
	}()
}

// QueryVectorIndex contacts our Python service to retrieve semantically related rows from the SQLite database
func QueryVectorIndex(queryText string, k int) []int64 {
	apiURL := "http://127.0.0.1:8417/query"
	payload := map[string]interface{}{
		"text": queryText,
		"k":    k,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(apiURL, "application/json", bytes.NewBuffer(jsonData))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var res struct {
		Results []struct {
			ID    string  `json:"id"`
			Score float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil
	}

	var rowIDs []int64
	for _, r := range res.Results {
		if id, err := strconv.ParseInt(r.ID, 10, 64); err == nil {
			// Only keep good matches (cosine distance thresholds depend on embeddings, usually score > 0.6 is useful)
			if r.Score > 0.55 {
				rowIDs = append(rowIDs, id)
			}
		}
	}
	return rowIDs
}

func getSettingsMarkup(chatSettings ai.ChatSettings, selector *tb.ReplyMarkup) *tb.ReplyMarkup {
	aggStatus := "❌"
	if chatSettings.Aggressive {
		aggStatus = "✅"
	}

	proStatus := "❌"
	if chatSettings.Proactive {
		proStatus = "✅"
	}

	sharpStatus := "❌"
	if chatSettings.Sharp {
		sharpStatus = "✅"
	}

	ownerStatus := "❌"
	if chatSettings.OwnerOnly {
		ownerStatus = "✅"
	}

	voiceStatus := "❌"
	if chatSettings.VoiceResponse {
		voiceStatus = "✅"
	}

	yapStatus := "Normal"
	if chatSettings.YapLevel == 1 {
		yapStatus = "Low"
	} else if chatSettings.YapLevel == 2 {
		yapStatus = "None"
	}

	btnAggressive := selector.Data(fmt.Sprintf("Aggressive: %s", aggStatus), "toggle_aggressive")
	btnProactive  := selector.Data(fmt.Sprintf("Proactive: %s", proStatus), "toggle_proactive")
	btnSharp      := selector.Data(fmt.Sprintf("Sharp: %s", sharpStatus), "toggle_sharp")
	btnOwnerOnly  := selector.Data(fmt.Sprintf("Owner Only: %s", ownerStatus), "toggle_owner_only")
	btnVoice      := selector.Data(fmt.Sprintf("Voice: %s", voiceStatus), "toggle_voice_response")
	btnYap        := selector.Data(fmt.Sprintf("Yap: %s", yapStatus), "toggle_yap")
	btnClose      := selector.Data("❌ Close Settings", "close_settings")

	selector.Inline(
		selector.Row(btnAggressive, btnProactive),
		selector.Row(btnSharp, btnOwnerOnly),
		selector.Row(btnVoice, btnYap),
		selector.Row(btnClose),
	)
	return selector
}

func getSettingsText(settings ai.ChatSettings) string {
	aggStatus := "Disabled ❌"
	if settings.Aggressive {
		aggStatus = "Enabled ✅"
	}
	proStatus := "Disabled ❌"
	if settings.Proactive {
		proStatus = "Enabled ✅"
	}
	sharpStatus := "Disabled ❌"
	if settings.Sharp {
		sharpStatus = "Enabled ✅"
	}
	ownerStatus := "Disabled ❌"
	if settings.OwnerOnly {
		ownerStatus = "Enabled ✅"
	}
	voiceStatus := "Disabled ❌"
	if settings.VoiceResponse {
		voiceStatus = "Enabled ✅"
	}
	yapStatus := "Normal (0) 🗣️"
	if settings.YapLevel == 1 {
		yapStatus = "Low (1) 🔇"
	} else if settings.YapLevel == 2 {
		yapStatus = "None (2) 🤫"
	}

	return fmt.Sprintf(
		"⚙️ <b>numpaobot Settings Panel</b>\n\n"+
			"Configure the bot's features for this chat:\n"+
			"• <b>Aggressive Roasting:</b> %s\n"+
			"• <b>Proactive Interactions:</b> %s\n"+
			"• <b>Sharp (Concise) Mode:</b> %s\n"+
			"• <b>Owner-Only Restriction:</b> %s\n"+
			"• <b>Voice Response Mode:</b> %s\n"+
			"• <b>Yap Level:</b> %s",
		aggStatus, proStatus, sharpStatus, ownerStatus, voiceStatus, yapStatus,
	)
}

func Setup(bot *tb.Bot, token string) {
	runRemindersDaemon(bot)

	currentThreadID := func(c tb.Context) int {
		if c.Message() == nil {
			return 0
		}
		return c.Message().ThreadID
	}

	sendWithTopic := func(c tb.Context, text string, opts ...interface{}) error {
		var sendOpt *tb.SendOptions
		var markup *tb.ReplyMarkup
		var newOpts []interface{}

		for _, opt := range opts {
			if so, ok := opt.(*tb.SendOptions); ok {
				sendOpt = so
			} else if rm, ok := opt.(*tb.ReplyMarkup); ok {
				markup = rm
			} else {
				newOpts = append(newOpts, opt)
			}
		}

		if sendOpt == nil {
			sendOpt = &tb.SendOptions{ParseMode: tb.ModeHTML}
		} else {
			if sendOpt.ParseMode == "" {
				sendOpt.ParseMode = tb.ModeHTML
			}
		}

		if c.Message() != nil {
			if c.Message().ThreadID != 0 {
				sendOpt.ThreadID = c.Message().ThreadID
			}
			if sendOpt.ReplyTo == nil {
				sendOpt.ReplyTo = c.Message()
			}
		}

		if markup != nil {
			sendOpt.ReplyMarkup = markup
		}

		newOpts = append(newOpts, sendOpt)
		return c.Send(text, newOpts...)
	}

	notifyWithTopic := func(c tb.Context, action tb.ChatAction) error {
		if c.Message() != nil && c.Message().ThreadID != 0 {
			return bot.Notify(c.Recipient(), action, c.Message().ThreadID)
		}
		return c.Notify(action)
	}

	bot.Use(func(next tb.HandlerFunc) tb.HandlerFunc {
		return func(c tb.Context) error {
			chat := c.Chat()
			sender := c.Sender()
			msg := c.Message()

			// Block commands from non-owners in group chats if we are checking setting permissions
			// For command restriction: only OwnerUsername (Kongsun) can invoke any commands (commands starting with / or system:)
			if msg != nil {
				msgText := strings.TrimSpace(msg.Text)
				if msg.Photo != nil || msg.Document != nil {
					msgText = strings.TrimSpace(msg.Caption)
				}
				isCommand := strings.HasPrefix(msgText, "/") || strings.HasPrefix(strings.ToLower(msgText), "system:")
				if isCommand && sender.Username != config.OwnerUsername {
					log.Printf("[Security] Restricted command attempted by non-owner user: %s (Command: %s)\n", sender.Username, msgText)
					// Silent ignore or response
					return nil
				}
			}

			if msg != nil && chat.Type != tb.ChatPrivate {
				var logText string
				if msg.Photo != nil {
					logText = "[Photo] " + msg.Caption
				} else if msg.Voice != nil {
					logText = "[Voice Note]"
				} else if msg.Document != nil {
					logText = "[Document] " + msg.Document.FileName
				} else {
					logText = msg.Text
				}
				if strings.TrimSpace(logText) != "" && !strings.HasPrefix(logText, "/") {
					senderName := sender.Username
					if senderName == "" {
						senderName = sender.FirstName
						if sender.LastName != "" {
							senderName += " " + sender.LastName
						}
					}
					ai.LogGroupMessage(chat.ID, msg.ThreadID, senderName, logText)
				}
			}

			if chat.Type == tb.ChatPrivate {
				if sender.Username == config.OwnerUsername {
					if config.ReadOwnerID() != chat.ID {
						_ = config.WriteOwnerID(chat.ID)
					}
					return next(c)
				}
				return nil
			}
			return next(c)
		}
	})

	// Command /start
	bot.Handle("/start", func(c tb.Context) error {
		return sendWithTopic(c, "Hello! I am an AI-powered assistant. Type any question, paste a link or attach a code file/document, or use settings!")
	})

	// Command /help
	bot.Handle("/help", func(c tb.Context) error {
		helpText := "Here are the available commands:\n" +
			"/start - Initialize the bot\n" +
			"/ping - Check if the bot is online\n" +
			"/help - Show this message\n\n" +
			"Admin/Owner Settings:\n" +
			"system: <new prompt> - Update the custom system configuration instructions in this chat.\n" +
			"/aggressive [on|off] - Toggle aggressive roasting mode in this chat.\n" +
			"/proactive [on|off] - Toggle proactive mode in this chat.\n" +
			"/sharp [on|off] - Toggle sharp mode (concise 1-2 sentence replies) in this chat.\n" +
			"/yap [0|1|2] - Set yapping limit (0: Normal, 1: Low yap, 2: No yap) in this chat.\n" +
			"/owneronly [on|off] - Toggle owner-only mode (ignores non-owner users) in this chat.\n\n" +
			"To search: use '/search <query>' to search the web."
		return sendWithTopic(c, helpText)
	})

	// Command /ping
	bot.Handle("/ping", func(c tb.Context) error {
		return sendWithTopic(c, "pong 🏓")
	})

	// Per-chat aggressive roasting setting
	bot.Handle("/aggressive", func(c tb.Context) error {
		chat := c.Chat()
		sender := c.Sender()

		isAdmin := false
		if sender.Username == config.OwnerUsername {
			isAdmin = true
		} else if chat.Type != tb.ChatPrivate {
			admins, err := bot.AdminsOf(chat)
			if err == nil {
				for _, adm := range admins {
					if adm.User.ID == sender.ID {
						isAdmin = true
						break
					}
				}
			}
		}

		if !isAdmin {
			return sendWithTopic(c, "You do not have permission to modify settings in this chat.")
		}

		args := c.Args()
		chatSettings := ai.GetChatSettings(chat.ID)
		if len(args) > 0 {
			val := strings.ToLower(args[0])
			if val == "on" || val == "true" {
				chatSettings.Aggressive = true
			} else if val == "off" || val == "false" {
				chatSettings.Aggressive = false
			} else {
				return sendWithTopic(c, "Usage: /aggressive [on|off]")
			}
		} else {
			chatSettings.Aggressive = !chatSettings.Aggressive
		}

		_ = ai.SaveChatSettings(chat.ID, chatSettings)

		status := "OFF"
		if chatSettings.Aggressive {
			status = "ON"
		}
		return sendWithTopic(c, fmt.Sprintf("Aggressive roasting mode is now %s for this chat.", status))
	})

	// Per-chat sharp setting
	bot.Handle("/sharp", func(c tb.Context) error {
		chat := c.Chat()
		sender := c.Sender()

		isAdmin := false
		if sender.Username == config.OwnerUsername {
			isAdmin = true
		} else if chat.Type != tb.ChatPrivate {
			admins, err := bot.AdminsOf(chat)
			if err == nil {
				for _, adm := range admins {
					if adm.User.ID == sender.ID {
						isAdmin = true
						break
					}
				}
			}
		}

		if !isAdmin {
			return sendWithTopic(c, "You do not have permission to modify settings in this chat.")
		}

		args := c.Args()
		chatSettings := ai.GetChatSettings(chat.ID)
		if len(args) > 0 {
			val := strings.ToLower(args[0])
			if val == "on" || val == "true" {
				chatSettings.Sharp = true
			} else if val == "off" || val == "false" {
				chatSettings.Sharp = false
			} else {
				return sendWithTopic(c, "Usage: /sharp [on|off]")
			}
		} else {
			chatSettings.Sharp = !chatSettings.Sharp
		}

		_ = ai.SaveChatSettings(chat.ID, chatSettings)

		status := "OFF"
		if chatSettings.Sharp {
			status = "ON"
		}
		return sendWithTopic(c, fmt.Sprintf("Sharp mode (super concise answers) is now %s for this chat.", status))
	})

	// Per-chat yap level setting
	bot.Handle("/yap", func(c tb.Context) error {
		chat := c.Chat()
		sender := c.Sender()

		isAdmin := false
		if sender.Username == config.OwnerUsername {
			isAdmin = true
		} else if chat.Type != tb.ChatPrivate {
			admins, err := bot.AdminsOf(chat)
			if err == nil {
				for _, adm := range admins {
					if adm.User.ID == sender.ID {
						isAdmin = true
						break
					}
				}
			}
		}

		if !isAdmin {
			return sendWithTopic(c, "You do not have permission to modify settings in this chat.")
		}

		args := c.Args()
		chatSettings := ai.GetChatSettings(chat.ID)
		if len(args) > 0 {
			val := args[0]
			level, err := strconv.Atoi(val)
			if err != nil || level < 0 || level > 2 {
				return sendWithTopic(c, "Usage: /yap [0|1|2]\n0 = Normal yap\n1 = Low yap (moderate)\n2 = No yap (extreme)")
			}
			chatSettings.YapLevel = level
		} else {
			// Cycle through 0 -> 1 -> 2 -> 0
			chatSettings.YapLevel = (chatSettings.YapLevel + 1) % 3
		}

		_ = ai.SaveChatSettings(chat.ID, chatSettings)

		levelName := "Normal (0)"
		if chatSettings.YapLevel == 1 {
			levelName = "Low (1)"
		} else if chatSettings.YapLevel == 2 {
			levelName = "No Yap (2)"
		}
		return sendWithTopic(c, fmt.Sprintf("Yapping level is now set to %s for this chat.", levelName))
	})

	// Per-chat listen to owner only setting
	bot.Handle("/owneronly", func(c tb.Context) error {
		chat := c.Chat()
		sender := c.Sender()

		if sender.Username != config.OwnerUsername {
			return sendWithTopic(c, "Only the owner (Kongsun) can modify this setting.")
		}

		args := c.Args()
		chatSettings := ai.GetChatSettings(chat.ID)
		if len(args) > 0 {
			val := strings.ToLower(args[0])
			if val == "on" || val == "true" {
				chatSettings.OwnerOnly = true
			} else if val == "off" || val == "false" {
				chatSettings.OwnerOnly = false
			} else {
				return sendWithTopic(c, "Usage: /owneronly [on|off]")
			}
		} else {
			chatSettings.OwnerOnly = !chatSettings.OwnerOnly
		}

		_ = ai.SaveChatSettings(chat.ID, chatSettings)

		status := "OFF"
		if chatSettings.OwnerOnly {
			status = "ON"
		}
		return sendWithTopic(c, fmt.Sprintf("Owner-only mode is now %s for this chat.", status))
	})

	// Per-chat proactive settings
	bot.Handle("/proactive", func(c tb.Context) error {
		chat := c.Chat()
		sender := c.Sender()

		isAdmin := false
		if sender.Username == config.OwnerUsername {
			isAdmin = true
		} else if chat.Type != tb.ChatPrivate {
			admins, err := bot.AdminsOf(chat)
			if err == nil {
				for _, adm := range admins {
					if adm.User.ID == sender.ID {
						isAdmin = true
						break
					}
				}
			}
		}

		if !isAdmin {
			return sendWithTopic(c, "You do not have permission to modify settings in this chat.")
		}

		args := c.Args()
		chatSettings := ai.GetChatSettings(chat.ID)
		if len(args) > 0 {
			val := strings.ToLower(args[0])
			if val == "on" || val == "true" {
				chatSettings.Proactive = true
			} else if val == "off" || val == "false" {
				chatSettings.Proactive = false
			} else {
				return sendWithTopic(c, "Usage: /proactive [on|off]")
			}
		} else {
			chatSettings.Proactive = !chatSettings.Proactive
		}

		_ = ai.SaveChatSettings(chat.ID, chatSettings)

		status := "OFF"
		if chatSettings.Proactive {
			status = "ON"
		}
		return sendWithTopic(c, fmt.Sprintf("Proactive mode is now %s for this chat.", status))
	})

	// Per-chat voice response settings
	bot.Handle("/voice", func(c tb.Context) error {
		chat := c.Chat()
		sender := c.Sender()

		isAdmin := false
		if sender.Username == config.OwnerUsername {
			isAdmin = true
		} else if chat.Type != tb.ChatPrivate {
			admins, err := bot.AdminsOf(chat)
			if err == nil {
				for _, adm := range admins {
					if adm.User.ID == sender.ID {
						isAdmin = true
						break
					}
				}
			}
		}

		if !isAdmin {
			return sendWithTopic(c, "You do not have permission to modify settings in this chat.")
		}

		args := c.Args()
		chatSettings := ai.GetChatSettings(chat.ID)
		if len(args) > 0 {
			val := strings.ToLower(args[0])
			if val == "on" || val == "true" {
				chatSettings.VoiceResponse = true
			} else if val == "off" || val == "false" {
				chatSettings.VoiceResponse = false
			} else {
				return sendWithTopic(c, "Usage: /voice [on|off]")
			}
		} else {
			chatSettings.VoiceResponse = !chatSettings.VoiceResponse
		}

		_ = ai.SaveChatSettings(chat.ID, chatSettings)

		status := "OFF"
		if chatSettings.VoiceResponse {
			status = "ON"
		}
		return sendWithTopic(c, fmt.Sprintf("Voice response mode is now %s for this chat.", status))
	})

	// Command /settings (Interactive inline settings panel)
	bot.Handle("/settings", func(c tb.Context) error {
		chat := c.Chat()
		sender := c.Sender()

		isAdmin := false
		if sender.Username == config.OwnerUsername {
			isAdmin = true
		} else if chat.Type != tb.ChatPrivate {
			admins, err := bot.AdminsOf(chat)
			if err == nil {
				for _, adm := range admins {
					if adm.User.ID == sender.ID {
						isAdmin = true
						break
					}
				}
			}
		}

		if !isAdmin {
			return sendWithTopic(c, "You do not have permission to access settings in this chat.")
		}

		chatSettings := ai.GetChatSettings(chat.ID)
		selector := &tb.ReplyMarkup{}
		markup := getSettingsMarkup(chatSettings, selector)

		return sendWithTopic(c, getSettingsText(chatSettings), markup)
	})

	// Unified Callback Query handler for settings toggles
	bot.Handle(tb.OnCallback, func(c tb.Context) error {
		cb := c.Callback()
		if cb == nil {
			return nil
		}

		chat := c.Chat()
		sender := c.Sender()
		if chat == nil || sender == nil {
			return nil
		}

		// Check permissions: only admin or owner can modify settings
		isAdmin := false
		if sender.Username == config.OwnerUsername {
			isAdmin = true
		} else if chat.Type != tb.ChatPrivate {
			admins, err := bot.AdminsOf(chat)
			if err == nil {
				for _, adm := range admins {
					if adm.User.ID == sender.ID {
						isAdmin = true
						break
					}
				}
			}
		}

		if !isAdmin {
			return c.Respond(&tb.CallbackResponse{
				Text:      "You do not have permission to modify settings.",
				ShowAlert: true,
			})
		}

		chatSettings := ai.GetChatSettings(chat.ID)
		action := cb.Data

		// Prevent non-owners from modifying owner_only mode
		if action == "toggle_owner_only" && sender.Username != config.OwnerUsername {
			return c.Respond(&tb.CallbackResponse{
				Text:      "Only the owner (Kongsun) can modify Owner-Only restriction.",
				ShowAlert: true,
			})
		}

		switch action {
		case "toggle_aggressive":
			chatSettings.Aggressive = !chatSettings.Aggressive
		case "toggle_proactive":
			chatSettings.Proactive = !chatSettings.Proactive
		case "toggle_sharp":
			chatSettings.Sharp = !chatSettings.Sharp
		case "toggle_owner_only":
			chatSettings.OwnerOnly = !chatSettings.OwnerOnly
		case "toggle_voice_response":
			chatSettings.VoiceResponse = !chatSettings.VoiceResponse
		case "toggle_yap":
			chatSettings.YapLevel = (chatSettings.YapLevel + 1) % 3
		case "close_settings":
			_ = c.Respond(&tb.CallbackResponse{})
			return c.Delete()
		default:
			// Not a settings action, do nothing
			return nil
		}

		_ = ai.SaveChatSettings(chat.ID, chatSettings)
		_ = c.Respond(&tb.CallbackResponse{
			Text: "Settings updated!",
		})

		selector := &tb.ReplyMarkup{}
		markup := getSettingsMarkup(chatSettings, selector)
		return c.Edit(getSettingsText(chatSettings), markup, tb.ModeHTML)
	})

	// Function schemas (Parallel searches + Deep Reading + User Memory + Reminders)
	searchTool := ai.ToolDefinition{
		Type: "function",
		Function: ai.Function{
			Name:        "search_web",
			Description: "Search the web for up-to-date real-time information, current dates, news, weather, or specific details.",
			Parameters: ai.Parameters{
				Type: "object",
				Properties: map[string]ai.Property{
					"queries": {
						Type:        "string",
						Description: "A comma-separated list of search queries (e.g. 'query 1, query 2'). Up to 3 queries.",
					},
				},
				Required: []string{"queries"},
			},
		},
	}
	fetchTool := ai.ToolDefinition{
		Type: "function",
		Function: ai.Function{
			Name:        "fetch_webpage",
			Description: "Download and read the full text content of a specific webpage URL to get detailed facts, articles, or logs.",
			Parameters: ai.Parameters{
				Type: "object",
				Properties: map[string]ai.Property{
					"url": {
						Type:        "string",
						Description: "The absolute HTTP or HTTPS URL to fetch.",
					},
				},
				Required: []string{"url"},
			},
		},
	}
	saveMemoryTool := ai.ToolDefinition{
		Type: "function",
		Function: ai.Function{
			Name:        "save_user_memory",
			Description: "Save or update a persistent personal fact, preference, or detail about the user so you remember it forever (e.g. key: 'favorite_drink', value: 'iced latte').",
			Parameters: ai.Parameters{
				Type: "object",
				Properties: map[string]ai.Property{
					"key": {
						Type:        "string",
						Description: "The unique attribute key (e.g. 'job', 'coding_preference', 'favorite_drink', 'location'). Use snake_case.",
					},
					"value": {
						Type:        "string",
						Description: "The fact details or preference value to save.",
					},
				},
				Required: []string{"key", "value"},
			},
		},
	}
	scheduleReminderTool := ai.ToolDefinition{
		Type: "function",
		Function: ai.Function{
			Name:        "schedule_reminder",
			Description: "Schedule a reminder notification to trigger and message the chat at a specific duration from now.",
			Parameters: ai.Parameters{
				Type: "object",
				Properties: map[string]ai.Property{
					"duration": {
						Type:        "string",
						Description: "The time duration from now before reminding, e.g. '5m' (5 minutes), '2h' (2 hours), '1d' (1 day), '30s' (30 seconds).",
					},
					"message": {
						Type:        "string",
						Description: "The message text to send for the reminder alert.",
					},
				},
				Required: []string{"duration", "message"},
			},
		},
	}
	generateImageTool := ai.ToolDefinition{
		Type: "function",
		Function: ai.Function{
			Name:        "generate_image",
			Description: "Generate an image using AI based on a descriptive text prompt.",
			Parameters: ai.Parameters{
				Type: "object",
				Properties: map[string]ai.Property{
					"prompt": {
						Type:        "string",
						Description: "Detailed text prompt describing the image to generate.",
					},
				},
				Required: []string{"prompt"},
			},
		},
	}
	runCodeTool := ai.ToolDefinition{
		Type: "function",
		Function: ai.Function{
			Name:        "run_code",
			Description: "Safely execute a Python script to perform mathematical equations, calculations, data processing, or algorithmic validations.",
			Parameters: ai.Parameters{
				Type: "object",
				Properties: map[string]ai.Property{
					"code": {
						Type:        "string",
						Description: "Python code block to execute.",
					},
				},
				Required: []string{"code"},
			},
		},
	}
	toolsList := []ai.ToolDefinition{searchTool, fetchTool, saveMemoryTool, scheduleReminderTool, generateImageTool, runCodeTool}

	// Unified handler for text, photo, and document messages
	handleIncoming := func(c tb.Context) error {
		msg := c.Message()
		if msg == nil {
			return nil
		}

		sender := c.Sender()
		chat := c.Chat()

		// Get chat settings
		chatSettings := ai.GetChatSettings(chat.ID)

		// OwnerOnly mode check: ignore anyone else if owner_only settings is active
		if chatSettings.OwnerOnly && sender.Username != config.OwnerUsername {
			log.Printf("[Filter] OwnerOnly mode active. Ignoring message from non-owner user: %s\n", sender.Username)
			return nil
		}

		// 1. Get the prompt text
		var msgText string
		if msg.Photo != nil {
			msgText = msg.Caption
		} else if msg.Document != nil {
			msgText = msg.Caption
		} else {
			msgText = msg.Text
		}

		// 2. Custom Per-Chat System Prompts (Update instructions per group)
		isSystemCommand := strings.HasPrefix(strings.ToLower(msgText), "system:") || strings.HasPrefix(strings.ToLower(msgText), "/system")
		if isSystemCommand {
			isAdmin := false
			if sender.Username == config.OwnerUsername {
				isAdmin = true
			} else if chat.Type != tb.ChatPrivate {
				admins, err := bot.AdminsOf(chat)
				if err == nil {
					for _, adm := range admins {
						if adm.User.ID == sender.ID {
							isAdmin = true
							break
						}
					}
				}
			}

			if isAdmin {
				newPrompt := ""
				if strings.HasPrefix(strings.ToLower(msgText), "system:") {
					newPrompt = strings.TrimSpace(msgText[len("system:"):])
				} else {
					newPrompt = strings.TrimSpace(msgText[len("/system"):])
				}

				if newPrompt == "" {
					return sendWithTopic(c, "Please provide instructions. Usage: system: <instructions>")
				}

				err := ai.SaveCustomPrompt(chat.ID, newPrompt)
				if err != nil {
					log.Printf("Error writing system prompt: %v\n", err)
					return sendWithTopic(c, "Error updating system configuration.")
				}
				return sendWithTopic(c, "System instructions updated successfully for this chat!")
			} else {
				return sendWithTopic(c, "You do not have permission to modify configuration in this chat.")
			}
		}

		// 3. Determine if the bot should reply
		isMentioned := false
		if chat.Type == tb.ChatPrivate {
			isMentioned = true
		} else {
			botUsername := "@" + bot.Me.Username
			if strings.Contains(msgText, botUsername) {
				isMentioned = true
				msgText = strings.ReplaceAll(msgText, botUsername, "")
				msgText = strings.TrimSpace(msgText)
			}
			if msg.ReplyTo != nil && msg.ReplyTo.Sender.ID == bot.Me.ID {
				isMentioned = true
			}
		}

		if !isMentioned {
			if chatSettings.Proactive && chat.Type != tb.ChatPrivate {
				if rand.Float64() < chatSettings.ProactiveRate {
					isMentioned = true
					log.Printf("[Proactive] Decided to interject in chat %s (%d) on message: '%s'\n", chat.Title, chat.ID, msgText)
				}
			}
		}

		if !isMentioned {
			return nil
		}

		// Trigger reaction "👀" immediately when the bot decides to reply
		go ReactToMessage(token, chat.ID, msg.ID, "👀")

		log.Printf("[Message] [Chat: %s (%s)] %s: %s\n", chat.Title, chat.Type, sender.Username, msgText)

		// 4. Scan for Photo to download and encode.
		var photoToAnalyze *tb.Photo
		if msg.Photo != nil {
			photoToAnalyze = msg.Photo
		} else if msg.ReplyTo != nil && msg.ReplyTo.Photo != nil {
			photoToAnalyze = msg.ReplyTo.Photo
		}

		// 5. Document/File Attachment Reader (read text attachments)
		var attachedFileContext string
		var targetDoc *tb.Document
		if msg.Document != nil {
			targetDoc = msg.Document
		} else if msg.ReplyTo != nil && msg.ReplyTo.Document != nil {
			targetDoc = msg.ReplyTo.Document
		}

		if targetDoc != nil {
			filename := strings.ToLower(targetDoc.FileName)
			isTextDoc := strings.HasSuffix(filename, ".txt") ||
				strings.HasSuffix(filename, ".go") ||
				strings.HasSuffix(filename, ".py") ||
				strings.HasSuffix(filename, ".js") ||
				strings.HasSuffix(filename, ".ts") ||
				strings.HasSuffix(filename, ".json") ||
				strings.HasSuffix(filename, ".md") ||
				strings.HasSuffix(filename, ".yaml") ||
				strings.HasSuffix(filename, ".yml") ||
				strings.HasSuffix(filename, ".env") ||
				strings.HasSuffix(filename, ".html") ||
				strings.HasSuffix(filename, ".css") ||
				strings.HasSuffix(filename, ".sh")

			if isTextDoc {
				log.Printf("[Document] Reading attached file: %s\n", targetDoc.FileName)
				notifyWithTopic(c, tb.Typing)

				tmpDocFile, err := os.CreateTemp("", "tgdoc-*.txt")
				if err == nil {
					tmpDocPath := tmpDocFile.Name()
					tmpDocFile.Close()
					defer os.Remove(tmpDocPath)

					err = bot.Download(&targetDoc.File, tmpDocPath)
					if err == nil {
						docBytes, readErr := os.ReadFile(tmpDocPath)
						if readErr == nil {
							contentLimit := 100 * 1024
							docText := string(docBytes)
							if len(docText) > contentLimit {
								docText = docText[:contentLimit] + "\n...[Truncated file due to length]"
							}
							attachedFileContext = fmt.Sprintf("\n\n[Attached File Content: \"%s\"]\n%s", targetDoc.FileName, docText)
							log.Printf("[Document] Successfully loaded %d bytes of text from file\n", len(docText))
						}
					}
				}
			}
		}

		// 6. Scan for manual Search queries (Web)
		var searchContext string
		var isWebSearch bool
		var query string

		msgTextLower := strings.ToLower(msgText)
		if strings.HasPrefix(msgTextLower, "/search ") {
			query = strings.TrimSpace(msgText[len("/search "):])
			isWebSearch = true
		} else if strings.HasPrefix(msgTextLower, "search ") {
			query = strings.TrimSpace(msgText[len("search "):])
			isWebSearch = true
		}

		if isWebSearch && query != "" {
			log.Printf("Performing manual web search for: %s\n", query)
			notifyWithTopic(c, tb.Typing)
			results, err := search.SearchWeb(query)
			if err != nil {
				log.Printf("Web search error: %v\n", err)
				searchContext = fmt.Sprintf("[Failed to retrieve web search results: %v]", err)
			} else {
				log.Printf("Web search succeeded: %d bytes\n", len(results))
				searchContext = results
			}
			msgText = query
		}

		// 7. Scan for URLs to download web page context
		var webpageContext string
		urlRegex := regexp.MustCompile(`https?://[^\s]+`)
		foundURL := urlRegex.FindString(msgText)
		if foundURL != "" {
			log.Printf("Found URL to fetch: %s\n", foundURL)
			notifyWithTopic(c, tb.Typing)
			text, err := search.FetchWebpageText(foundURL)
			if err != nil {
				log.Printf("Error fetching webpage: %v\n", err)
				webpageContext = fmt.Sprintf("[Failed to retrieve content from URL: %v]", err)
			} else {
				log.Printf("Webpage fetched successfully. Extract size: %d chars\n", len(text))
				webpageContext = text
			}
		}

		// 8. Extract Sender name
		senderName := sender.Username
		if senderName == "" {
			senderName = sender.FirstName
			if sender.LastName != "" {
				senderName += " " + sender.LastName
			}
		}

		// 9. Construct user message (multimodal if photo present)
		var userMsg ai.Message
		var finalMsgText string
		if msg.ReplyTo != nil {
			repliedSender := msg.ReplyTo.Sender.Username
			if repliedSender == "" {
				repliedSender = msg.ReplyTo.Sender.FirstName
				if msg.ReplyTo.Sender.LastName != "" {
					repliedSender += " " + msg.ReplyTo.Sender.LastName
				}
			}

			// If replying to a voice note, transcribe it if not already transcribed
			repliedText := msg.ReplyTo.Text
			if msg.ReplyTo.Voice != nil && repliedText == "" {
				log.Printf("[Voice Reply] Downloading and transcribing replied voice note...\n")
				notifyWithTopic(c, tb.Typing)
				tempFile, err := os.CreateTemp("", "tgvoice-reply-*.ogg")
				if err == nil {
					tempOggPath := tempFile.Name()
					tempFile.Close()
					defer os.Remove(tempOggPath)

					err = bot.Download(&msg.ReplyTo.Voice.File, tempOggPath)
					if err == nil {
						tempMp3Path := tempOggPath + ".mp3"
						defer os.Remove(tempMp3Path)

						cmd := fmt.Sprintf("/usr/bin/ffmpeg -y -i %s -acodec libmp3lame -aq 2 %s", tempOggPath, tempMp3Path)
						ffmpegCmd := exec.Command("/usr/bin/bash", "-c", cmd)
						if err := ffmpegCmd.Run(); err == nil {
							trans, err := ai.TranscribeAudio(tempMp3Path)
							if err == nil {
								repliedText = "[Voice Note Transcribed: \"" + trans + "\"]"
								log.Printf("[Voice Reply] Transcription succeeded: %s\n", trans)
							}
						}
					}
				}
			}

			if repliedText != "" {
				finalMsgText = fmt.Sprintf("[Replying to %s: \"%s\"]\n\n[%s]: %s", repliedSender, repliedText, senderName, msgText)
			} else {
				finalMsgText = fmt.Sprintf("[%s]: %s", senderName, msgText)
			}
		} else {
			finalMsgText = fmt.Sprintf("[%s]: %s", senderName, msgText)
		}

		if attachedFileContext != "" {
			finalMsgText += attachedFileContext
		}

		if photoToAnalyze != nil {
			log.Printf("Downloading photo for analysis...\n")
			notifyWithTopic(c, tb.Typing)
			base64Data, mimeType, err := getPhotoBase64(bot, photoToAnalyze)
			if err != nil {
				log.Printf("Error downloading or encoding photo: %v\n", err)
				userMsg = ai.Message{Role: "user", Content: finalMsgText}
			} else {
				log.Printf("Photo download and base64 encoding complete. Mimetype: %s\n", mimeType)
				contentBlocks := []ai.ContentBlock{
					{
						Type: "text",
						Text: finalMsgText,
					},
					{
						Type: "image_url",
						ImageUrl: &ai.ImageUrlInfo{
							URL: fmt.Sprintf("data:%s;base64,%s", mimeType, base64Data),
						},
					},
				}
				userMsg = ai.Message{Role: "user", Content: contentBlocks}
			}
		} else {
			userMsg = ai.Message{Role: "user", Content: finalMsgText}
		}

		threadID := currentThreadID(c)
		ai.AppendToHistory(chat.ID, threadID, userMsg)

		// Manual search context injection if triggered via /search
		if searchContext != "" {
			ai.AppendToHistory(chat.ID, threadID, ai.Message{
				Role:    "system",
				Content: fmt.Sprintf("Search results context: %s", searchContext),
			})
		}

		// Retrieve history for sending to AI
		chatHistory := ai.GetHistory(chat.ID, threadID)

		// Option 1: Load Persistent User Memory
		// We use immutable Telegram user ID as key to prevent profile resets on username changes
		userKey := fmt.Sprintf("id_%d", sender.ID)
		savedMemory := ai.GetUserMemory(userKey)
		if savedMemory != "" {
			chatHistory = append([]ai.Message{{
				Role:    "system",
				Content: fmt.Sprintf("[Persistent User Memory Facts about %s:\n%s]", senderName, savedMemory),
			}}, chatHistory...)
		}

		// Option 2: Group Digest Trigger check
		isDigestTrigger := strings.Contains(strings.ToLower(msgText), "what did i miss") ||
			strings.Contains(strings.ToLower(msgText), "summarize the chat") ||
			strings.Contains(strings.ToLower(msgText), "summarise") ||
			strings.Contains(msgText, "រឿងអីខ្លះ") ||
			strings.Contains(msgText, "សង្ខេប")

		if isDigestTrigger && chat.Type != tb.ChatPrivate {
			recentLogs := ai.GetRecentGroupLogs(chat.ID, threadID, 100)
			if recentLogs != "" {
				chatHistory = append([]ai.Message{{
					Role:    "system",
					Content: fmt.Sprintf("[Recent Group Chat logs for Digest/Summary context:\n%s]", recentLogs),
				}}, chatHistory...)
				log.Println("[Digest] Injected group chat log context for summary query")
			}
		}

		// Option 3: Semantic memory query using TurboVec
		// Find relevant historical rows using cosine similarity match
		if !isDigestTrigger {
			matchingRowIDs := QueryVectorIndex(msgText, 3)
			if len(matchingRowIDs) > 0 {
				var semanticFragments []string
				for _, rowID := range matchingRowIDs {
					// We query SQLite locally in a safe way without importing db object directly (using ai's InitDB handles it)
					var textContent string
					err := ai.GetDB().QueryRow("SELECT content FROM chat_history WHERE id = ? AND chat_id = ? AND thread_id = ?", rowID, chat.ID, threadID).Scan(&textContent)
					if err == nil && !strings.HasPrefix(textContent, "[") && !strings.HasPrefix(textContent, "{") {
						semanticFragments = append(semanticFragments, textContent)
					}
				}
				if len(semanticFragments) > 0 {
					semanticContext := strings.Join(semanticFragments, "\n---\n")
					chatHistory = append([]ai.Message{{
						Role:    "system",
						Content: fmt.Sprintf("[Possibly Relevant Past Conversation context from memory:\n%s]", semanticContext),
					}}, chatHistory...)
					log.Printf("[Semantic Memory] Injected %d matches from TurboVec\n", len(semanticFragments))
				}
			}
		}

		// Option 1: Load Custom Per-Chat System Prompt from SQLite
		customPrompt := ai.GetCustomPrompt(chat.ID)
		if customPrompt != "" {
			chatHistory = append([]ai.Message{{
				Role:    "system",
				Content: fmt.Sprintf("[Custom System Prompt Override: %s]", customPrompt),
			}}, chatHistory...)
		}

		// Inject Accumulated Chat History Summary if available to preserve long context efficiently
		accumulatedSummary := ai.GetChatSummary(chat.ID, threadID)
		if accumulatedSummary != "" {
			chatHistory = append([]ai.Message{{
				Role:    "system",
				Content: fmt.Sprintf("[Summary of previous part of this conversation: %s]", accumulatedSummary),
			}}, chatHistory...)
		}

		// Override system instructions dynamically with the custom chat's settings (aggressive, etc)
		var customPromptOverride string
		if chatSettings.Aggressive {
			customPromptOverride = "\n[AGGRESSIVE MODE ACTIVE] You must respond in a highly aggressive, sarcastic, roasting, and biting manner. Do not hold back your wit or edge; make sharp and mockingly clever observations about the message and group members. Avoid being polite or generic."
		} else {
			customPromptOverride = "\n[NORMAL MODE ACTIVE] Respond in a helpful, friendly, and respectful manner. Do not be overly aggressive or sarcastic."
		}
		if chatSettings.Sharp {
			customPromptOverride += "\n[SHARP MODE ACTIVE] You must respond very concisely. Be extremely brief, direct, and one-sentence or two-sentence max. Get straight to the point. No fluff or conversational filler."
		}
		if chatSettings.YapLevel == 1 {
			customPromptOverride += "\n[YAP LEVEL LOW] Respond concisely and briefly. Get to the point quickly, avoid unnecessary details, pleasantries, or wordiness. Keep it at a moderate 1-2 sentence maximum depth."
		} else if chatSettings.YapLevel == 2 {
			customPromptOverride += "\n[YAP LEVEL NONE] You must speak extremely concisely. Answer direct questions in just 1-5 words. Do not elaborate, do not use pleasantries, and do not explain unless explicitly asked. Completely cut out all unnecessary words."
		}
		chatHistory = append([]ai.Message{{
			Role:    "system",
			Content: customPromptOverride,
		}}, chatHistory...)

		// Show typing indicator
		notifyWithTopic(c, tb.Typing)

		// Recursive agent loop
		maxLoops := 4
		var aiResponseMsg ai.ResponseMessage
		sawToolCalls := false

		for loop := 0; loop < maxLoops; loop++ {
			var err error
			var currentTools []ai.ToolDefinition = toolsList
			if loop == maxLoops-1 {
				currentTools = nil
				chatHistory = append(chatHistory, ai.Message{
					Role:    "user",
					Content: "You have already received tool results. Do not request more tools. Use the available search/tool results and answer the user's latest question directly. If the results are incomplete, say what is known and what could not be confirmed.",
				})
			}

			aiResponseMsg, err = ai.GetAIResponseWithTools(chat.ID, chatHistory, webpageContext, currentTools)
			if err != nil {
				log.Printf("AI Error: %v\n", err)
				return sendWithTopic(c, "Sorry, I had trouble processing that request.")
			}

			if len(aiResponseMsg.ToolCalls) == 0 {
				break
			}

			log.Printf("[Agent Loop %d/%d] AI requested %d tool calls\n", loop+1, maxLoops, len(aiResponseMsg.ToolCalls))
			sawToolCalls = true

			toolCallsMsg := ai.Message{
				Role:      "assistant",
				ToolCalls: aiResponseMsg.ToolCalls,
				Content:   "", // Ensure Content is empty or a blank string, not nil
			}
			chatHistory = append(chatHistory, toolCallsMsg)

			type toolResultStruct struct {
				toolCallID string
				toolName   string
				results    string
			}

			var wg sync.WaitGroup
			resultsChan := make(chan toolResultStruct, len(aiResponseMsg.ToolCalls))

			for _, toolCall := range aiResponseMsg.ToolCalls {
				if toolCall.Function.Name == "search_web" {
					var args struct {
						Queries string `json:"queries"`
					}
					_ = json.Unmarshal([]byte(toolCall.Function.Arguments), &args)
					queriesList := strings.Split(args.Queries, ",")

					wg.Add(1)
					go func(tcID string, queries []string) {
						defer wg.Done()
						var combinedResults []string
						for _, singleQuery := range queries {
							q := strings.TrimSpace(singleQuery)
							if q == "" {
								continue
							}
							log.Printf("[Parallel Search] Launching: %s\n", q)
							res, err := search.SearchWeb(q)
							if err != nil {
								combinedResults = append(combinedResults, fmt.Sprintf("Query '%s' failed: %v", q, err))
							} else {
								combinedResults = append(combinedResults, fmt.Sprintf("Query: '%s'\n%s", q, res))
							}
						}
						resultsChan <- toolResultStruct{
							toolCallID: tcID,
							toolName:   "search_web",
							results:    strings.Join(combinedResults, "\n---\n"),
						}
					}(toolCall.ID, queriesList)

				} else if toolCall.Function.Name == "fetch_webpage" {
					var args struct {
						URL string `json:"url"`
					}
					_ = json.Unmarshal([]byte(toolCall.Function.Arguments), &args)

					wg.Add(1)
					go func(tcID string, targetURL string) {
						defer wg.Done()
						log.Printf("[Deep Reading] Fetching webpage: %s\n", targetURL)
						res, err := search.FetchWebpageText(targetURL)
						if err != nil {
							resultsChan <- toolResultStruct{
								toolCallID: tcID,
								toolName:   "fetch_webpage",
								results:    fmt.Sprintf("[Failed to fetch webpage %s: %v]", targetURL, err),
							}
						} else {
							resultsChan <- toolResultStruct{
								toolCallID: tcID,
								toolName:   "fetch_webpage",
								results:    fmt.Sprintf("Fetched content from URL %s:\n%s", targetURL, res),
							}
						}
					}(toolCall.ID, args.URL)

				} else if toolCall.Function.Name == "save_user_memory" {
					var args struct {
						Key   string `json:"key"`
						Value string `json:"value"`
					}
					_ = json.Unmarshal([]byte(toolCall.Function.Arguments), &args)

					existingMem := ai.GetUserMemory(userKey)
					var memMap map[string]string
					if existingMem != "" {
						_ = json.Unmarshal([]byte(existingMem), &memMap)
					}
					if memMap == nil {
						memMap = make(map[string]string)
					}
					memMap[args.Key] = args.Value

					updatedJSON, _ := json.Marshal(memMap)
					err := ai.SaveUserMemory(userKey, string(updatedJSON))

					var status string
					if err != nil {
						status = fmt.Sprintf("Failed to save fact: %v", err)
					} else {
						status = fmt.Sprintf("Successfully saved fact: %s = %s", args.Key, args.Value)
					}

					resultsChan <- toolResultStruct{
						toolCallID: toolCall.ID,
						toolName:   "save_user_memory",
						results:    status,
					}

				} else if toolCall.Function.Name == "schedule_reminder" {
					var args struct {
						Duration string `json:"duration"`
						Message  string `json:"message"`
					}
					_ = json.Unmarshal([]byte(toolCall.Function.Arguments), &args)

					re := regexp.MustCompile(`^(\d+)([smhd])$`)
					m := re.FindStringSubmatch(strings.ToLower(strings.TrimSpace(args.Duration)))
					var durationSec int64 = 0
					if len(m) > 2 {
						val, _ := strconv.ParseInt(m[1], 10, 64)
						unit := m[2]
						switch unit {
						case "s":
							durationSec = val
						case "m":
							durationSec = val * 60
						case "h":
							durationSec = val * 3600
						case "d":
							durationSec = val * 86400
						}
					}

					var status string
					if durationSec == 0 {
						status = "Failed: Invalid duration format. Use e.g. '5m' or '2h'"
					} else {
						runAtUnix := time.Now().Unix() + durationSec
						threadID := 0
						if c.Message() != nil {
							threadID = c.Message().ThreadID
						}
						err := ai.AddScheduledTask(chat.ID, threadID, args.Message, runAtUnix)
						if err != nil {
							status = fmt.Sprintf("Failed to schedule: %v", err)
						} else {
							runAtTime := time.Unix(runAtUnix, 0).Format("15:04:05")
							status = fmt.Sprintf("Successfully scheduled reminder for message: '%s' in %s (at %s)", args.Message, args.Duration, runAtTime)
						}
					}

					resultsChan <- toolResultStruct{
						toolCallID: toolCall.ID,
						toolName:   "schedule_reminder",
						results:    status,
					}
				} else if toolCall.Function.Name == "generate_image" {
					var args struct {
						Prompt string `json:"prompt"`
					}
					_ = json.Unmarshal([]byte(toolCall.Function.Arguments), &args)

					wg.Add(1)
					go func(tcID string, promptStr string) {
						defer wg.Done()
						log.Printf("[Agent Tool] Generating image: %s\n", promptStr)

						apiKey := os.Getenv("CLIPROXY_API_KEY")
						baseURL := os.Getenv("CLIPROXY_BASE_URL")
						if baseURL == "" {
							baseURL = "http://localhost:8317/v1"
						}
						if apiKey == "" {
							apiKey = "sk-lks"
						}

						url := fmt.Sprintf("%s/images/generations", baseURL)
						payloadMap := map[string]interface{}{
							"model":  "gpt-image-2",
							"prompt": promptStr,
							"n":      1,
							"size":   "1024x1024",
						}
						jsonData, _ := json.Marshal(payloadMap)

						var status string
						client := &http.Client{Timeout: 60 * time.Second}
						req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
						if err != nil {
							status = fmt.Sprintf("Failed to create request: %v", err)
						} else {
							req.Header.Set("Content-Type", "application/json")
							req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", apiKey))

							resp, err := client.Do(req)
							if err != nil {
								status = fmt.Sprintf("HTTP request failed: %v", err)
							} else {
								defer resp.Body.Close()
								bodyBytes, readErr := io.ReadAll(resp.Body)
								if readErr != nil {
									status = fmt.Sprintf("Failed to read response body: %v", readErr)
								} else if resp.StatusCode != http.StatusOK {
									status = fmt.Sprintf("API returned status %d: %s", resp.StatusCode, string(bodyBytes))
								} else {
									type ImageGenerationResponse struct {
										Data []struct {
											URL     string `json:"url"`
											B64Json string `json:"b64_json"`
										} `json:"data"`
									}
									var apiResp ImageGenerationResponse
									if unmarshalErr := json.Unmarshal(bodyBytes, &apiResp); unmarshalErr != nil {
										status = fmt.Sprintf("Failed to parse API response: %v. Raw: %s", unmarshalErr, string(bodyBytes))
									} else if len(apiResp.Data) == 0 {
										status = "API returned empty data list"
									} else {
										var imageBytes []byte
										var decodeErr error
										item := apiResp.Data[0]

										if item.B64Json != "" {
											imageBytes, decodeErr = base64.StdEncoding.DecodeString(item.B64Json)
										} else if item.URL != "" {
											dResp, dErr := http.Get(item.URL)
											if dErr != nil {
												decodeErr = dErr
											} else {
												defer dResp.Body.Close()
												imageBytes, decodeErr = io.ReadAll(dResp.Body)
											}
										} else {
											decodeErr = fmt.Errorf("both b64_json and url are empty")
										}

										if decodeErr != nil {
											status = fmt.Sprintf("Failed to get image bytes: %v", decodeErr)
										} else {
											tempFile, tempErr := os.CreateTemp("", "numpaobot-image-*.png")
											if tempErr != nil {
												status = fmt.Sprintf("Failed to create temp file: %v", tempErr)
											} else {
												tempName := tempFile.Name()
												_, _ = tempFile.Write(imageBytes)
												tempFile.Close()
												defer os.Remove(tempName)

												opts := &tb.SendOptions{}
												if c.Message() != nil {
													if c.Message().ThreadID != 0 {
														opts.ThreadID = c.Message().ThreadID
													}
													opts.ReplyTo = c.Message()
												}
												photo := &tb.Photo{
													File:    tb.FromDisk(tempName),
													Caption: fmt.Sprintf("🎨 %s", promptStr),
												}
												_, sendErr := bot.Send(chat, photo, opts)
												if sendErr != nil {
													status = fmt.Sprintf("Successfully generated image but failed to send to chat: %v", sendErr)
												} else {
													status = "Successfully generated and sent the image to the chat."
												}
											}
										}
									}
								}
							}
						}

						resultsChan <- toolResultStruct{
							toolCallID: tcID,
							toolName:   "generate_image",
							results:    status,
						}
					}(toolCall.ID, args.Prompt)

				} else if toolCall.Function.Name == "run_code" {
					var args struct {
						Code string `json:"code"`
					}
					_ = json.Unmarshal([]byte(toolCall.Function.Arguments), &args)

					wg.Add(1)
					go func(tcID string, codeStr string) {
						defer wg.Done()
						log.Printf("[Agent Tool] Running Python code:\n%s\n", codeStr)

						var status string
						tempFile, err := os.CreateTemp("", "numpaobot-code-*.py")
						if err != nil {
							status = fmt.Sprintf("Failed to create temp code file: %v", err)
						} else {
							tempName := tempFile.Name()
							_, _ = tempFile.WriteString(codeStr)
							tempFile.Close()
							defer os.Remove(tempName)

							ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
							defer cancel()

							cmd := exec.CommandContext(ctx, "/home/kofra/.hermes/hermes-agent/venv/bin/python3", tempName)
							var stdout, stderr bytes.Buffer
							cmd.Stdout = &stdout
							cmd.Stderr = &stderr

							runErr := cmd.Run()
							if ctx.Err() == context.DeadlineExceeded {
								status = "Execution timed out (limit: 15s)."
							} else {
								outStr := stdout.String()
								errStr := stderr.String()
								if runErr != nil {
									status = fmt.Sprintf("Execution failed: %v\nStdout:\n%s\nStderr:\n%s", runErr, outStr, errStr)
								} else {
									status = fmt.Sprintf("Execution succeeded.\nStdout:\n%s\nStderr:\n%s", outStr, errStr)
								}
							}
						}

						resultsChan <- toolResultStruct{
							toolCallID: tcID,
							toolName:   "run_code",
							results:    status,
						}
					}(toolCall.ID, args.Code)
				}
			}

			wg.Wait()
			close(resultsChan)

			for res := range resultsChan {
				toolMsg := ai.Message{
					Role:       "tool",
					Name:       res.toolName,
					ToolCallID: res.toolCallID,
					Content:    res.results,
				}
				chatHistory = append(chatHistory, toolMsg)
			}

			notifyWithTopic(c, tb.Typing)
		}

		if strings.TrimSpace(aiResponseMsg.Content) == "" && sawToolCalls {
			log.Println("[Reply] Tool loop ended without text. Running one forced final answer generation...")
			chatHistory = append(chatHistory, ai.Message{
				Role:    "system",
				Content: "Final response required now. Write a normal text answer for the user based on the messages and tool results above. Do not return tool calls. Do not return empty content.",
			})
			var err error
			aiResponseMsg, err = ai.GetAIResponseWithTools(chat.ID, chatHistory, webpageContext, nil)
			if err != nil {
				log.Printf("Final AI Error: %v\n", err)
				return sendWithTopic(c, "Sorry, I had trouble processing that request.")
			}
		}

		if strings.TrimSpace(aiResponseMsg.Content) == "" {
			log.Printf("[Reply] AI response content is empty after final generation, sending fallback message")
			return sendWithTopic(c, "I received your message, but I was unable to formulate a response. Please try asking again.")
		}

		// Save final text reply into history
		assistantMsg := ai.Message{Role: "assistant", Content: aiResponseMsg.Content}
		ai.AppendToHistory(chat.ID, threadID, assistantMsg)

		// Option 3: Index both user query and assistant reply in the vector database
		// 1. Index the assistant reply (which is the last inserted row)
		var assistantRowID int64
		err := ai.GetDB().QueryRow("SELECT id FROM chat_history WHERE chat_id = ? AND thread_id = ? ORDER BY id DESC LIMIT 1", chat.ID, threadID).Scan(&assistantRowID)
		if err == nil {
			AddToVectorIndex(assistantRowID, aiResponseMsg.Content)
		}

		// 2. Index the user query (which is the second to last inserted row)
		var userRowID int64
		var userRole string
		err = ai.GetDB().QueryRow("SELECT id, role FROM chat_history WHERE chat_id = ? AND thread_id = ? ORDER BY id DESC LIMIT 1 OFFSET 1", chat.ID, threadID).Scan(&userRowID, &userRole)
		if err == nil && userRole == "user" {
			AddToVectorIndex(userRowID, msgText)
		}

		// Run history compression check asynchronously to keep response delivery fast
		go ai.CompressAndSummarizeHistory(chat.ID, threadID)

		log.Printf("[Reply] Sending reply: %s\n", aiResponseMsg.Content)

		// Send text response directly. (Removed voice synthesis backend)
		chunks := splitMessage(aiResponseMsg.Content, 4000)
		var sendErr error
		for _, chunk := range chunks {
			sendErr = sendWithTopic(c, chunk, &tb.SendOptions{ParseMode: tb.ModeHTML})
			if sendErr != nil {
				log.Printf("Send Error with HTML: %v\n", sendErr)
				sendErr = sendWithTopic(c, stripHTML(chunk))
			}
		}
		return sendErr
	}

	// Handle text messages
	bot.Handle(tb.OnText, handleIncoming)

	// Handle bot being added to a group
	bot.Handle(tb.OnAddedToGroup, func(c tb.Context) error {
		sender := c.Sender()
		senderUsername := ""
		if sender != nil {
			senderUsername = sender.Username
		}
		if senderUsername != config.OwnerUsername {
			log.Printf("[Security] Bot added to group by non-owner: %s. Leaving...", senderUsername)
			_ = sendWithTopic(c, "Only my owner can invite me to groups. Leaving...")
			return bot.Leave(c.Chat())
		}
		log.Printf("[Security] Bot successfully added to group by owner: %s", senderUsername)
		return nil
	})

	// Handle photo messages
	bot.Handle(tb.OnPhoto, handleIncoming)

	// Handle document messages (Added Option 2: Document/File attachment reader)
	bot.Handle(tb.OnDocument, handleIncoming)

	// Handle voice messages
	bot.Handle(tb.OnVoice, func(c tb.Context) error {
		msg := c.Message()
		if msg == nil || msg.Voice == nil {
			return nil
		}

		isMentioned := false
		chat := c.Chat()
		if chat.Type == tb.ChatPrivate {
			isMentioned = true
		} else {
			if msg.ReplyTo != nil && msg.ReplyTo.Sender.ID == bot.Me.ID {
				isMentioned = true
			}
		}

		if !isMentioned {
			return nil
		}

		log.Printf("[Voice] Received voice note from %s in chat %s (%d)\n", c.Sender().Username, chat.Title, chat.ID)

		tempFile, err := os.CreateTemp("", "tgvoice-*.ogg")
		if err != nil {
			log.Printf("Error creating temp voice file: %v\n", err)
			return nil
		}
		tempOggPath := tempFile.Name()
		tempFile.Close()
		defer os.Remove(tempOggPath)

		notifyWithTopic(c, tb.Typing)
		err = bot.Download(&msg.Voice.File, tempOggPath)
		if err != nil {
			log.Printf("Error downloading voice file: %v\n", err)
			return nil
		}

		tempMp3Path := tempOggPath + ".mp3"
		defer os.Remove(tempMp3Path)

		cmd := fmt.Sprintf("/usr/bin/ffmpeg -y -i %s -acodec libmp3lame -aq 2 %s", tempOggPath, tempMp3Path)
		execCmd := "/usr/bin/bash"
		args := []string{"-c", cmd}

		proc, err := os.StartProcess(execCmd, append([]string{execCmd}, args...), &os.ProcAttr{
			Files: []*os.File{nil, nil, os.Stderr},
		})
		if err != nil {
			log.Printf("Error starting ffmpeg: %v\n", err)
			return nil
		}

		state, err := proc.Wait()
		if err != nil || !state.Success() {
			log.Printf("ffmpeg conversion failed: %v\n", err)
			return nil
		}

		transcription, err := ai.TranscribeAudio(tempMp3Path)
		if err != nil {
			log.Printf("Transcription error: %v\n", err)
			return sendWithTopic(c, "Sorry, I couldn't transcribe that voice message.")
		}

		log.Printf("[Voice] Transcribed text: \"%s\"\n", transcription)

		msg.Text = transcription
		return handleIncoming(c)
	})
}

func splitMessage(text string, maxLen int) []string {
	if len(text) <= maxLen {
		return []string{text}
	}
	var chunks []string
	lines := strings.Split(text, "\n")
	var currentBuilder strings.Builder

	for _, line := range lines {
		if len(line) > maxLen {
			if currentBuilder.Len() > 0 {
				chunks = append(chunks, currentBuilder.String())
				currentBuilder.Reset()
			}
			runes := []rune(line)
			for i := 0; i < len(runes); i += maxLen {
				end := i + maxLen
				if end > len(runes) {
					end = len(runes)
				}
				chunks = append(chunks, string(runes[i:end]))
			}
			continue
		}
		if currentBuilder.Len()+len(line)+1 > maxLen {
			chunks = append(chunks, currentBuilder.String())
			currentBuilder.Reset()
		}
		currentBuilder.WriteString(line + "\n")
	}
	if currentBuilder.Len() > 0 {
		chunks = append(chunks, currentBuilder.String())
	}
	return chunks
}

var htmlTagRegex = regexp.MustCompile(`(?i)</?[a-zA-Z][a-zA-Z0-9]*(?:\s+[^>]*)?>`)

func stripHTML(s string) string {
	return htmlTagRegex.ReplaceAllString(s, "")
}
