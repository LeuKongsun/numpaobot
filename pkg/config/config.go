package config

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

const (
	SystemPromptFile = "/home/kofra/app/telegram-bot/system_prompt.txt"
	OwnerIDFile      = "/home/kofra/app/telegram-bot/owner_id.txt"
	SettingsFile     = "/home/kofra/app/telegram-bot/settings.json"
	OwnerUsername    = "Kongsun"
	MaxHistoryLen    = 20
)

type Settings struct {
	Aggressive    bool    `json:"aggressive"`
	Proactive     bool    `json:"proactive"`
	ProactiveRate float64 `json:"proactive_rate"`
	Sharp         bool    `json:"sharp"`
	OwnerOnly     bool    `json:"owner_only"`
	YapLevel      int     `json:"yap_level"` // 0: normal, 1: low (medium yapping), 2: none (no yapping)
}

func ReadSettings() Settings {
	s := Settings{
		Aggressive:    false,
		Proactive:     false,
		ProactiveRate: 0.05,
		Sharp:         false,
		OwnerOnly:     false,
		YapLevel:      0,
	}
	data, err := os.ReadFile(SettingsFile)
	if err != nil {
		_ = WriteSettings(s)
		return s
	}
	_ = json.Unmarshal(data, &s)
	return s
}

func WriteSettings(s Settings) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(SettingsFile, data, 0644)
}

func ReadSystemPrompt() string {
	data, err := os.ReadFile(SystemPromptFile)
	if err != nil {
		defaultPrompt := "You are a helpful, friendly, and concise AI assistant in a Telegram group chat. Respond naturally to all general conversations and questions."
		_ = os.WriteFile(SystemPromptFile, []byte(defaultPrompt), 0644)
		return defaultPrompt
	}
	return string(data)
}

func WriteSystemPrompt(prompt string) error {
	return os.WriteFile(SystemPromptFile, []byte(prompt), 0644)
}

func ReadOwnerID() int64 {
	data, err := os.ReadFile(OwnerIDFile)
	if err != nil {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func WriteOwnerID(id int64) error {
	return os.WriteFile(OwnerIDFile, []byte(strconv.FormatInt(id, 10)), 0644)
}
