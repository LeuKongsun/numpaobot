package main

import (
	"log"
	"os"
	"time"

	"telegram-bot/pkg/bot"

	"github.com/joho/godotenv"
	tb "gopkg.in/telebot.v3"
)

func main() {
	// Load .env file if it exists
	_ = godotenv.Load()

	// Initialize Chat History Database
	bot.SetupDB()

	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		log.Fatal("TELEGRAM_BOT_TOKEN environment variable is required")
	}

	pref := tb.Settings{
		Token:  token,
		Poller: &tb.LongPoller{Timeout: 10 * time.Second},
	}

	b, err := tb.NewBot(pref)
	if err != nil {
		log.Fatal(err)
		return
	}

	log.Printf("Bot started successfully: @%s\n", b.Me.Username)

	bot.Setup(b, token)

	b.Start()
}
