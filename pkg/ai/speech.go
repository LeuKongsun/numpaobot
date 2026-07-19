package ai

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"time"
)

// GenerateSpeech converts text to an Ogg Opus voice message file using gtts-cli and ffmpeg.
// Returns the absolute file path to the generated .ogg file, which must be deleted by the caller.
func GenerateSpeech(text string) (string, error) {
	// 1. Create a temp file for the raw mp3 output
	tmpMp3, err := os.CreateTemp("", "numpaobot-speech-*.mp3")
	if err != nil {
		return "", fmt.Errorf("failed to create temp mp3: %w", err)
	}
	tmpMp3Path := tmpMp3.Name()
	tmpMp3.Close()
	defer os.Remove(tmpMp3Path)

	// 2. Create a temp file for the final ogg output
	tmpOgg, err := os.CreateTemp("", "numpaobot-speech-*.ogg")
	if err != nil {
		return "", fmt.Errorf("failed to create temp ogg: %w", err)
	}
	tmpOggPath := tmpOgg.Name()
	tmpOgg.Close()

	// 3. Call gtts-cli to generate MP3
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	gttsCmd := exec.CommandContext(ctx, "gtts-cli", "-l", "en", "-o", tmpMp3Path, text)
	if output, err := gttsCmd.CombinedOutput(); err != nil {
		os.Remove(tmpOggPath)
		return "", fmt.Errorf("gtts-cli failed: %w, output: %s", err, string(output))
	}

	// 4. Transcode to Telegram-compatible Ogg Opus using ffmpeg
	ffmpegCmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-i", tmpMp3Path, "-c:a", "libopus", "-b:a", "16k", "-vbr", "on", tmpOggPath)
	if output, err := ffmpegCmd.CombinedOutput(); err != nil {
		os.Remove(tmpOggPath)
		return "", fmt.Errorf("ffmpeg transcode failed: %w, output: %s", err, string(output))
	}

	log.Printf("[Speech] Generated voice note successfully: %s\n", tmpOggPath)
	return tmpOggPath, nil
}
