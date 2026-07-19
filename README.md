# Go Telegram Bot

A safe, lightweight, group-friendly Telegram bot written in Go.

## Prerequisites

1. Install Go (v1.18+)
2. Get a Telegram Bot token from [@BotFather](https://t.me/BotFather)

## Setup

1. Copy the `.env.example` file to `.env`:
   ```bash
   cp .env.example .env
   ```
2. Put your Telegram Bot token in the `.env` file.

## Running the Bot

Initialize Go modules and download dependencies:
```bash
go mod init telegram-bot
go mod tidy
```

Run the bot:
```bash
go run main.go
```
