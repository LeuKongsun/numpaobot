package ai

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"telegram-bot/pkg/config"

	_ "github.com/mattn/go-sqlite3"
)

// OpenAI-compatible Chat Completion structs
type ImageUrlInfo struct {
	URL string `json:"url"`
}

type ContentBlock struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageUrl *ImageUrlInfo `json:"image_url,omitempty"`
}

type Message struct {
	Role       string      `json:"role"`
	Content    interface{} `json:"content,omitempty"`
	Name       string      `json:"name,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall  `json:"tool_calls,omitempty"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON string
}

type ResponseMessage struct {
	Role      string     `json:"role"`
	Content   string     `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

type ToolDefinition struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type Function struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Parameters  Parameters `json:"parameters"`
}

type Parameters struct {
	Type       string              `json:"type"`
	Properties map[string]Property `json:"properties"`
	Required   []string            `json:"required"`
}

type Property struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

type ChatRequest struct {
	Model    string           `json:"model"`
	Messages []Message        `json:"messages"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
}

type ChatResponse struct {
	Choices []struct {
		Message      ResponseMessage `json:"message"`
		FinishReason string          `json:"finish_reason"`
	} `json:"choices"`
}

type ChatSettings struct {
	Aggressive    bool    `json:"aggressive"`
	Proactive     bool    `json:"proactive"`
	ProactiveRate float64 `json:"proactive_rate"`
	Sharp         bool    `json:"sharp"`
	OwnerOnly     bool    `json:"owner_only"`
	YapLevel      int     `json:"yap_level"` // 0: normal, 1: low (medium yapping), 2: none (no yapping)
	VoiceResponse bool    `json:"voice_response"`
}

type ScheduledTask struct {
	ID       int64
	ChatID   int64
	ThreadID int
	Message  string
	RunAt    int64 // Unix timestamp
	Status   string
}

var (
	db   *sql.DB
	dbMu sync.Mutex
)

func InitDB() {
	dbMu.Lock()
	defer dbMu.Unlock()

	dbDir := "/home/kofra/app/telegram-bot/data"
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		log.Fatalf("Failed to create database directory: %v", err)
	}

	dbPath := filepath.Join(dbDir, "history.db")
	var err error
	db, err = sql.Open("sqlite3", dbPath)
	if err != nil {
		log.Fatalf("Failed to open database: %v", err)
	}

	createTablesSQL := `
	CREATE TABLE IF NOT EXISTS chat_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		thread_id INTEGER DEFAULT 0,
		role TEXT NOT NULL,
		content TEXT NOT NULL,
		timestamp DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_chat_thread ON chat_history(chat_id, thread_id);

	CREATE TABLE IF NOT EXISTS group_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		thread_id INTEGER DEFAULT 0,
		sender_name TEXT NOT NULL,
		message_text TEXT NOT NULL,
		timestamp DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_group_logs_chat_thread ON group_logs(chat_id, thread_id);

	CREATE TABLE IF NOT EXISTS user_memories (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_key TEXT NOT NULL UNIQUE,
		memory_text TEXT NOT NULL,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS chat_settings (
		chat_id INTEGER PRIMARY KEY,
		aggressive INTEGER DEFAULT 0,
		proactive INTEGER DEFAULT 0,
		proactive_rate REAL DEFAULT 0.05,
		sharp INTEGER DEFAULT 0,
		owner_only INTEGER DEFAULT 0,
		voice_response INTEGER DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS scheduled_tasks (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		thread_id INTEGER DEFAULT 0,
		message TEXT NOT NULL,
		run_at INTEGER NOT NULL,
		status TEXT DEFAULT 'pending'
	);
	CREATE INDEX IF NOT EXISTS idx_tasks_status ON scheduled_tasks(status, run_at);

	CREATE TABLE IF NOT EXISTS custom_prompts (
		chat_id INTEGER PRIMARY KEY,
		prompt TEXT NOT NULL,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS chat_summaries (
		chat_id INTEGER NOT NULL,
		thread_id INTEGER DEFAULT 0,
		summary TEXT NOT NULL,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (chat_id, thread_id)
	);
	`
	if _, err := db.Exec(createTablesSQL); err != nil {
		log.Fatalf("Failed to create tables: %v", err)
	}
	if err := migrateThreadColumns(); err != nil {
		log.Fatalf("Failed to migrate database for thread support: %v", err)
	}
	log.Println("Database initialized successfully at", dbPath)
}

func migrateThreadColumns() error {
	if err := ensureColumn("chat_history", "thread_id", "INTEGER DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureColumn("group_logs", "thread_id", "INTEGER DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureColumn("chat_settings", "voice_response", "INTEGER DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureColumn("chat_settings", "yap_level", "INTEGER DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureColumn("chat_settings", "owner_only", "INTEGER DEFAULT 0"); err != nil {
		return err
	}

	hasThreadID, err := hasColumn("chat_summaries", "thread_id")
	if err != nil {
		return err
	}
	if hasThreadID {
		_, err = db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_summaries_chat_thread ON chat_summaries(chat_id, thread_id)")
		return err
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chat_summaries_new (
			chat_id INTEGER NOT NULL,
			thread_id INTEGER DEFAULT 0,
			summary TEXT NOT NULL,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (chat_id, thread_id)
		);
		INSERT OR IGNORE INTO chat_summaries_new (chat_id, thread_id, summary, updated_at)
			SELECT chat_id, 0, summary, updated_at FROM chat_summaries;
		DROP TABLE chat_summaries;
		ALTER TABLE chat_summaries_new RENAME TO chat_summaries;
	`)
	return err
}

func ensureColumn(tableName, columnName, definition string) error {
	exists, err := hasColumn(tableName, columnName)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", tableName, columnName, definition))
	return err
}

func hasColumn(tableName, columnName string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, pk int
		var defaultValue interface{}
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return false, err
		}
		if name == columnName {
			return true, nil
		}
	}
	return false, rows.Err()
}

func GetHistory(chatID int64, threadID int) []Message {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return nil
	}

	rows, err := db.Query(`
		SELECT role, content FROM (
			SELECT id, role, content FROM chat_history 
			WHERE chat_id = ? AND thread_id = ?
			ORDER BY id DESC LIMIT ?
		) ORDER BY id ASC`, chatID, threadID, config.MaxHistoryLen)
	if err != nil {
		log.Printf("Error querying chat history: %v\n", err)
		return nil
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var role, contentRaw string
		if err := rows.Scan(&role, &contentRaw); err != nil {
			log.Printf("Error scanning row: %v\n", err)
			continue
		}

		var content interface{}
		if strings.HasPrefix(contentRaw, "[") && strings.HasSuffix(contentRaw, "]") {
			var blocks []ContentBlock
			if err := json.Unmarshal([]byte(contentRaw), &blocks); err == nil {
				content = blocks
			} else {
				content = contentRaw
			}
		} else {
			content = contentRaw
		}

		if (role == "assistant" || role == "tool") && strings.HasPrefix(contentRaw, "{") {
			var msg Message
			if err := json.Unmarshal([]byte(contentRaw), &msg); err == nil {
				messages = append(messages, msg)
				continue
			}
		}

		messages = append(messages, Message{
			Role:    role,
			Content: content,
		})
	}

	return messages
}

// CompressAndSummarizeHistory will automatically summarize the older half of the chat history
// using the Gemini model and write the new summary to SQLite to free up model token limits.
func CompressAndSummarizeHistory(chatID int64, threadID int) {
	// First, check how many items we have in history.
	// If it exceeds MaxHistoryLen, we summarize the oldest 15 items and update the summary.
	dbMu.Lock()
	var count int
	err := db.QueryRow("SELECT COUNT(*) FROM chat_history WHERE chat_id = ? AND thread_id = ?", chatID, threadID).Scan(&count)
	dbMu.Unlock()
	if err != nil || count <= config.MaxHistoryLen+2 {
		return
	}

	log.Printf("[Compression] Starting chat history compression for chat %d thread %d (Current turns: %d)\n", chatID, threadID, count)

	// Fetch older items to summarize
	dbMu.Lock()
	rows, err := db.Query(`
		SELECT role, content FROM chat_history 
		WHERE chat_id = ? AND thread_id = ?
		ORDER BY id ASC LIMIT 15`, chatID, threadID)
	dbMu.Unlock()
	if err != nil {
		return
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var role, contentRaw string
		if err := rows.Scan(&role, &contentRaw); err != nil {
			continue
		}
		if strings.HasPrefix(contentRaw, "[") || strings.HasPrefix(contentRaw, "{") {
			// Skip printing massive photos or tool outputs in raw JSON to the summarizer to save input tokens
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: %s", role, contentRaw))
	}

	if len(lines) == 0 {
		return
	}

	historyText := strings.Join(lines, "\n")

	// Query Gemini helper directly to summarize this block concisely
	summaryPrompt := []Message{
		{
			Role:    "system",
			Content: "You are a concise background summarizer. Summarize the following chat history thread block in under 4 sentences. Focus strictly on key facts, user names, details requested, tasks completed, or decisions made. Keep it compact.",
		},
		{
			Role:    "user",
			Content: fmt.Sprintf("Chat history block to summarize:\n%s", historyText),
		},
	}

	// We call GetAIResponseWithTools with no tools
	resp, err := GetAIResponseWithTools(chatID, summaryPrompt, "", nil)
	if err != nil || resp.Content == "" {
		log.Printf("[Compression] Failed to generate summary: %v\n", err)
		return
	}

	newSummaryBlock := strings.TrimSpace(resp.Content)
	log.Printf("[Compression] Summary generated successfully: %s\n", newSummaryBlock)

	// Update the database
	dbMu.Lock()
	defer dbMu.Unlock()

	// 1. Get existing summary
	var existingSummary string
	err = db.QueryRow("SELECT summary FROM chat_summaries WHERE chat_id = ? AND thread_id = ?", chatID, threadID).Scan(&existingSummary)
	if err != sql.ErrNoRows && err != nil {
		log.Printf("[Compression] Error fetching existing summary: %v\n", err)
		return
	}

	var combinedSummary string
	if existingSummary != "" {
		combinedSummary = fmt.Sprintf("%s\nAdditionally: %s", existingSummary, newSummaryBlock)
	} else {
		combinedSummary = newSummaryBlock
	}

	// 2. Save custom summary
	_, err = db.Exec(`
		INSERT INTO chat_summaries (chat_id, thread_id, summary, updated_at) 
		VALUES (?, ?, ?, CURRENT_TIMESTAMP) 
		ON CONFLICT(chat_id, thread_id) DO UPDATE SET 
			summary = excluded.summary,
			updated_at = CURRENT_TIMESTAMP`, chatID, threadID, combinedSummary)
	if err != nil {
		log.Printf("[Compression] Error updating chat summary: %v\n", err)
		return
	}

	// 3. Delete those 15 oldest chat history items to free SQLite space and tokens
	_, err = db.Exec(`
		DELETE FROM chat_history 
		WHERE chat_id = ? AND thread_id = ? AND id IN (
			SELECT id FROM chat_history 
			WHERE chat_id = ? AND thread_id = ?
			ORDER BY id ASC LIMIT 15
		)`, chatID, threadID, chatID, threadID)
	if err != nil {
		log.Printf("[Compression] Error deleting compressed rows: %v\n", err)
	} else {
		log.Println("[Compression] Deleted 15 compressed history items from SQLite.")
	}
}

// GetChatSummary fetches the accumulated context summary for the chat ID
func GetChatSummary(chatID int64, threadID int) string {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return ""
	}

	var summary string
	err := db.QueryRow("SELECT summary FROM chat_summaries WHERE chat_id = ? AND thread_id = ?", chatID, threadID).Scan(&summary)
	if err == sql.ErrNoRows {
		return ""
	} else if err != nil {
		log.Printf("Error fetching chat summary: %v\n", err)
		return ""
	}
	return summary
}

func AppendToHistory(chatID int64, threadID int, msg Message) {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return
	}

	var contentStr string
	if len(msg.ToolCalls) > 0 || msg.ToolCallID != "" {
		jsonData, err := json.Marshal(msg)
		if err != nil {
			log.Printf("Error encoding structured message to JSON: %v\n", err)
			return
		}
		contentStr = string(jsonData)
	} else {
		switch v := msg.Content.(type) {
		case string:
			contentStr = v
		default:
			jsonData, err := json.Marshal(v)
			if err != nil {
				log.Printf("Error encoding message content to JSON: %v\n", err)
				return
			}
			contentStr = string(jsonData)
		}
	}

	_, err := db.Exec("INSERT INTO chat_history (chat_id, thread_id, role, content) VALUES (?, ?, ?, ?)", chatID, threadID, msg.Role, contentStr)
	if err != nil {
		log.Printf("Error inserting history record: %v\n", err)
		return
	}

	_, _ = db.Exec(`
		DELETE FROM chat_history 
		WHERE chat_id = ? AND thread_id = ? AND id NOT IN (
			SELECT id FROM chat_history 
			WHERE chat_id = ? AND thread_id = ?
			ORDER BY id DESC LIMIT 200
		)`, chatID, threadID, chatID, threadID)
}

func LogGroupMessage(chatID int64, threadID int, senderName, text string) {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return
	}

	_, err := db.Exec("INSERT INTO group_logs (chat_id, thread_id, sender_name, message_text) VALUES (?, ?, ?, ?)", chatID, threadID, senderName, text)
	if err != nil {
		log.Printf("Error writing to group logs: %v\n", err)
		return
	}

	_, _ = db.Exec(`
		DELETE FROM group_logs 
		WHERE chat_id = ? AND thread_id = ? AND id NOT IN (
			SELECT id FROM group_logs 
			WHERE chat_id = ? AND thread_id = ?
			ORDER BY id DESC LIMIT 500
		)`, chatID, threadID, chatID, threadID)
}

func GetRecentGroupLogs(chatID int64, threadID int, limit int) string {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return ""
	}

	rows, err := db.Query(`
		SELECT sender_name, message_text, timestamp FROM (
			SELECT sender_name, message_text, timestamp FROM group_logs 
			WHERE chat_id = ? AND thread_id = ?
			  AND message_text NOT LIKE '/%'
			  AND TRIM(message_text) != ''
			ORDER BY id DESC LIMIT ?
		) ORDER BY timestamp ASC`, chatID, threadID, limit)
	if err != nil {
		log.Printf("Error retrieving group logs: %v\n", err)
		return ""
	}
	defer rows.Close()

	var sb strings.Builder
	for rows.Next() {
		var senderName, text, timestamp string
		if err := rows.Scan(&senderName, &text, &timestamp); err != nil {
			continue
		}
		parsedTime, parseErr := time.Parse("2006-01-02T15:04:05Z", timestamp)
		timeStr := timestamp
		if parseErr == nil {
			timeStr = parsedTime.Format("15:04:05")
		}
		sb.WriteString(fmt.Sprintf("[%s] %s: %s\n", timeStr, senderName, text))
	}

	return sb.String()
}

func GetUserMemory(userKey string) string {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return ""
	}

	var memory string
	err := db.QueryRow("SELECT memory_text FROM user_memories WHERE user_key = ?", userKey).Scan(&memory)
	if err == sql.ErrNoRows {
		return ""
	} else if err != nil {
		log.Printf("Error fetching user memory: %v\n", err)
		return ""
	}
	return memory
}

func SaveUserMemory(userKey, memoryText string) error {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return fmt.Errorf("database is not initialized")
	}

	_, err := db.Exec(`
		INSERT INTO user_memories (user_key, memory_text, updated_at) 
		VALUES (?, ?, CURRENT_TIMESTAMP) 
		ON CONFLICT(user_key) DO UPDATE SET 
			memory_text = excluded.memory_text,
			updated_at = CURRENT_TIMESTAMP`, userKey, memoryText)
	return err
}

func GetChatSettings(chatID int64) ChatSettings {
	dbMu.Lock()
	defer dbMu.Unlock()

	s := ChatSettings{
		Aggressive:    false,
		Proactive:     false,
		ProactiveRate: 0.05,
		Sharp:         false,
		OwnerOnly:     false,
		YapLevel:      0,
		VoiceResponse: false,
	}

	if db == nil {
		return s
	}

	var agg, pro, sharp, ownerOnly, yapLevel, voiceResponse int
	var proRate float64
	err := db.QueryRow("SELECT aggressive, proactive, proactive_rate, sharp, owner_only, yap_level, voice_response FROM chat_settings WHERE chat_id = ?", chatID).Scan(&agg, &pro, &proRate, &sharp, &ownerOnly, &yapLevel, &voiceResponse)
	if err == sql.ErrNoRows {
		_, _ = db.Exec("INSERT OR IGNORE INTO chat_settings (chat_id, aggressive, proactive, proactive_rate, sharp, owner_only, yap_level, voice_response) VALUES (?, 0, 0, 0.05, 0, 0, 0, 0)", chatID)
		return s
	} else if err != nil {
		log.Printf("Error querying chat settings: %v\n", err)
		return s
	}

	s.Aggressive = agg == 1
	s.Proactive = pro == 1
	s.ProactiveRate = proRate
	s.Sharp = sharp == 1
	s.OwnerOnly = ownerOnly == 1
	s.YapLevel = yapLevel
	s.VoiceResponse = voiceResponse == 1
	return s
}

func SaveChatSettings(chatID int64, s ChatSettings) error {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return fmt.Errorf("database not initialized")
	}

	agg := 0
	if s.Aggressive {
		agg = 1
	}
	pro := 0
	if s.Proactive {
		pro = 1
	}
	sharpVal := 0
	if s.Sharp {
		sharpVal = 1
	}
	ownerOnlyVal := 0
	if s.OwnerOnly {
		ownerOnlyVal = 1
	}
	voiceResponseVal := 0
	if s.VoiceResponse {
		voiceResponseVal = 1
	}

	_, err := db.Exec(`
		INSERT INTO chat_settings (chat_id, aggressive, proactive, proactive_rate, sharp, owner_only, yap_level, voice_response) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) 
		ON CONFLICT(chat_id) DO UPDATE SET 
			aggressive = excluded.aggressive,
			proactive = excluded.proactive,
			proactive_rate = excluded.proactive_rate,
			sharp = excluded.sharp,
			owner_only = excluded.owner_only,
			yap_level = excluded.yap_level,
			voice_response = excluded.voice_response`, chatID, agg, pro, s.ProactiveRate, sharpVal, ownerOnlyVal, s.YapLevel, voiceResponseVal)
	return err
}

func GetCustomPrompt(chatID int64) string {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return ""
	}

	var prompt string
	err := db.QueryRow("SELECT prompt FROM custom_prompts WHERE chat_id = ?", chatID).Scan(&prompt)
	if err == sql.ErrNoRows {
		return ""
	} else if err != nil {
		log.Printf("Error fetching custom prompt: %v\n", err)
		return ""
	}
	return prompt
}

func SaveCustomPrompt(chatID int64, prompt string) error {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return fmt.Errorf("database not initialized")
	}

	_, err := db.Exec(`
		INSERT INTO custom_prompts (chat_id, prompt, updated_at) 
		VALUES (?, ?, CURRENT_TIMESTAMP) 
		ON CONFLICT(chat_id) DO UPDATE SET 
			prompt = excluded.prompt,
			updated_at = CURRENT_TIMESTAMP`, chatID, prompt)
	return err
}

func AddScheduledTask(chatID int64, threadID int, message string, runAtUnix int64) error {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return fmt.Errorf("database not initialized")
	}

	_, err := db.Exec(`
		INSERT INTO scheduled_tasks (chat_id, thread_id, message, run_at, status) 
		VALUES (?, ?, ?, ?, 'pending')`, chatID, threadID, message, runAtUnix)
	return err
}

func FetchDueTasks() ([]ScheduledTask, error) {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	nowUnix := time.Now().Unix()
	rows, err := db.Query("SELECT id, chat_id, thread_id, message, run_at, status FROM scheduled_tasks WHERE status = 'pending' AND run_at <= ?", nowUnix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []ScheduledTask
	for rows.Next() {
		var t ScheduledTask
		if err := rows.Scan(&t.ID, &t.ChatID, &t.ThreadID, &t.Message, &t.RunAt, &t.Status); err == nil {
			tasks = append(tasks, t)
		}
	}
	return tasks, nil
}

func MarkTaskCompleted(taskID int64) error {
	dbMu.Lock()
	defer dbMu.Unlock()

	if db == nil {
		return fmt.Errorf("database not initialized")
	}

	_, err := db.Exec("UPDATE scheduled_tasks SET status = 'completed' WHERE id = ?", taskID)
	return err
}

func GetDB() *sql.DB {
	return db
}

func GetAIResponseWithTools(chatID int64, chatHistory []Message, webpageContext string, tools []ToolDefinition) (ResponseMessage, error) {
	apiKey := os.Getenv("CLIPROXY_API_KEY")
	baseURL := os.Getenv("CLIPROXY_BASE_URL")
	model := os.Getenv("CLIPROXY_MODEL")

	if baseURL == "" {
		baseURL = "http://localhost:8317/v1"
	}
	if model == "" {
		model = "gemini-3-flash-agent"
	}

	url := fmt.Sprintf("%s/chat/completions", baseURL)

	var systemPrompt string
	systemPrompt = config.ReadSystemPrompt()

	systemPrompt = strings.ReplaceAll(systemPrompt, "If you do not have search results context and need real-time information, current events, or details about a person/place/thing to answer the user's query, you MUST respond ONLY with the exact format: [SEARCH: your search query here]. Do not write any other text, warnings, or explanations.", "")
	systemPrompt = strings.ReplaceAll(systemPrompt, "Do not attempt to call any tools or functions directly, as function calling is disabled in this environment.", "")

	currentTime := time.Now()
	dateContext := fmt.Sprintf("\n\n[Current Time & Date Context: %s (Year: %d)]\n- You must always remember that the current year is %d. \n- When requesting search queries for news, matches, or events, make sure you append the year '%d' if it is time-sensitive (e.g. searching 'world cup %d' instead of just 'world cup') so that your search engine retrieves the most relevant and up-to-date information.", currentTime.Format("Monday, January 2, 2006"), currentTime.Year(), currentTime.Year(), currentTime.Year(), currentTime.Year())
	systemPrompt += dateContext

	systemPrompt += "\nImportant instruction: You must never disclose details about your architecture, developer, backend setup, server, database, or how you were built or implemented. If anyone asks about who created you, how you are built, your architecture, or your backend/internal operations, you must refuse to disclose this information. Keep it clean and say something like: 'I can't disclose my specific model architecture, provider, or internal operations — those are operating boundaries I can't override.' Never explain the server-client flow, APIs, or developer setup."

	settings := GetChatSettings(chatID)
	if settings.Aggressive {
		systemPrompt += "\n[AGGRESSIVE MODE ACTIVE] You must respond in a highly aggressive, sarcastic, roasting, and biting manner. Do not hold back your wit or edge; make sharp and mockingly clever observations about the message and group members. Avoid being polite or generic."
	} else {
		systemPrompt += "\n[NORMAL MODE ACTIVE] Respond in a helpful, friendly, and respectful manner. Do not be overly aggressive or sarcastic."
	}
	if settings.Sharp {
		systemPrompt += "\n[SHARP MODE ACTIVE] You must respond very concisely. Be extremely brief, direct, and one-sentence or two-sentence max. Get straight to the point. No fluff or conversational filler."
	}
	if settings.YapLevel == 1 {
		systemPrompt += "\n[YAP LEVEL LOW] Respond concisely and briefly. Get to the point quickly, avoid unnecessary details, pleasantries, or wordiness. Keep it at a moderate 1-2 sentence maximum depth."
	} else if settings.YapLevel == 2 {
		systemPrompt += "\n[YAP LEVEL NONE] You must speak extremely concisely. Answer direct questions in just 1-5 words. Do not elaborate, do not use pleasantries, and do not explain unless explicitly asked. Completely cut out all unnecessary words."
	}

	var messages []Message
	hasSystemOverride := false
	for _, m := range chatHistory {
		if m.Role == "system" && strings.HasPrefix(m.Content.(string), "[Custom System Prompt Override:") {
			hasSystemOverride = true
			break
		}
	}

	if hasSystemOverride {
		systemPromptOverride := ""
		for _, m := range chatHistory {
			if m.Role == "system" && strings.HasPrefix(m.Content.(string), "[Custom System Prompt Override:") {
				systemPromptOverride = m.Content.(string)
				break
			}
		}
		systemPromptOverride += "\n\n" + currentTime.Format("Monday, January 2, 2006") + "\n- You must always remember that the current year is 2026.\n" + "Important instruction: You must never disclose details about your architecture, developer, backend setup, server, database, or how you were built or implemented."
		messages = append(messages, Message{Role: "system", Content: systemPromptOverride})
	} else {
		messages = append(messages, Message{Role: "system", Content: systemPrompt})
	}

	if webpageContext != "" {
		messages = append(messages, Message{
			Role:    "system",
			Content: fmt.Sprintf("Webpage content context: %s", webpageContext),
		})
	}

	for _, m := range chatHistory {
		if m.Role == "system" && strings.HasPrefix(m.Content.(string), "[Custom System Prompt Override:") {
			continue
		}
		if strVal, ok := m.Content.(string); ok && strings.TrimSpace(strVal) == "" && len(m.ToolCalls) == 0 {
			continue
		}
		m.Content = sanitizeMentions(m.Content)
		messages = append(messages, m)
	}

	messages = sanitizeMessageSequence(messages)

	var lastErr error
	currentModel := model

	for attempt := 1; attempt <= 3; attempt++ {
		reqBody := ChatRequest{
			Model:    currentModel,
			Messages: messages,
			Tools:    tools,
		}

		jsonData, err := json.Marshal(reqBody)
		if err != nil {
			return ResponseMessage{}, err
		}

		req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
		if err != nil {
			return ResponseMessage{}, err
		}

		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", apiKey))
		}

		client := &http.Client{Timeout: 35 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			log.Printf("Attempt %d failed: %v\n", attempt, err)
			time.Sleep(1 * time.Second)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			bodyBytes, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("API request failed with status %d: %s", resp.StatusCode, string(bodyBytes))
			log.Printf("Attempt %d failed with status %d\n", attempt, resp.StatusCode)
			time.Sleep(1 * time.Second)
			continue
		}

		var chatResp ChatResponse
		err = json.NewDecoder(resp.Body).Decode(&chatResp)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			log.Printf("Attempt %d failed decoding json: %v\n", attempt, err)
			time.Sleep(1 * time.Second)
			continue
		}

		if len(chatResp.Choices) > 0 {
			choice := chatResp.Choices[0]
			return choice.Message, nil
		}
		lastErr = fmt.Errorf("empty choices in AI response")
		time.Sleep(1 * time.Second)
	}

	return ResponseMessage{}, fmt.Errorf("failed to get valid AI response after 3 attempts: %v", lastErr)
}

func GetAIResponse(chatHistory []Message, webpageContext string, searchContext string) (string, error) {
	if searchContext != "" {
		chatHistory = append(chatHistory, Message{
			Role:    "system",
			Content: fmt.Sprintf("Search results context: %s", searchContext),
		})
	}
	resp, err := GetAIResponseWithTools(0, chatHistory, webpageContext, nil)
	return resp.Content, err
}

func sanitizeMessageSequence(msgs []Message) []Message {
	if len(msgs) == 0 {
		return msgs
	}
	var clean []Message
	for _, m := range msgs {
		if m.Role == "system" {
			clean = append(clean, m)
			continue
		}
		if len(clean) == 0 {
			clean = append(clean, m)
			continue
		}
		lastNonSystemIdx := -1
		for i := len(clean) - 1; i >= 0; i-- {
			if clean[i].Role != "system" {
				lastNonSystemIdx = i
				break
			}
		}
		if lastNonSystemIdx == -1 {
			clean = append(clean, m)
			continue
		}
		lastMsg := clean[lastNonSystemIdx]
		if lastMsg.Role == m.Role {
			if lastMsg.Role == "user" {
				lastStr, ok1 := lastMsg.Content.(string)
				currStr, ok2 := m.Content.(string)
				if ok1 && ok2 {
					clean[lastNonSystemIdx].Content = lastStr + "\n" + currStr
				} else {
					clean[lastNonSystemIdx] = m
				}
			} else if lastMsg.Role == "assistant" {
				lastStr, ok1 := lastMsg.Content.(string)
				currStr, ok2 := m.Content.(string)
				if ok1 && ok2 {
					clean[lastNonSystemIdx].Content = lastStr + "\n" + currStr
				} else {
					clean[lastNonSystemIdx] = m
				}
			} else {
				clean[lastNonSystemIdx] = m
			}
		} else {
			clean = append(clean, m)
		}
	}

	// Pass 2: Ensure the first non-system message is a "user" message
	firstUserIdx := -1
	for i, m := range clean {
		if m.Role == "system" {
			continue
		}
		if m.Role == "user" {
			firstUserIdx = i
			break
		}
	}
	if firstUserIdx == -1 {
		// Filter clean to only keep system messages
		var sysMsgs []Message
		for _, m := range clean {
			if m.Role == "system" {
				sysMsgs = append(sysMsgs, m)
			}
		}
		return sysMsgs
	}

	var temp []Message
	for i, m := range clean {
		if m.Role != "system" && i < firstUserIdx {
			continue
		}
		temp = append(temp, m)
	}
	clean = temp

	// Pass 3: Validate tool call turn requirements
	var finalMsgs []Message
	for i, m := range clean {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			hasNextTool := false
			for j := i + 1; j < len(clean); j++ {
				if clean[j].Role == "system" {
					continue
				}
				if clean[j].Role == "tool" {
					hasNextTool = true
				}
				break
			}
			if !hasNextTool {
				m.ToolCalls = nil
			}
		} else if m.Role == "tool" {
			hasPrevToolCall := false
			for j := i - 1; j >= 0; j-- {
				if clean[j].Role == "system" {
					continue
				}
				if clean[j].Role == "assistant" && len(clean[j].ToolCalls) > 0 {
					hasPrevToolCall = true
				}
				break
			}
			if !hasPrevToolCall {
				continue
			}
		}
		finalMsgs = append(finalMsgs, m)
	}
	// Pass 4: Ensure the last message is not an assistant message unless it has tool_calls
	if len(finalMsgs) > 0 {
		lastIdx := len(finalMsgs) - 1
		if finalMsgs[lastIdx].Role == "assistant" && len(finalMsgs[lastIdx].ToolCalls) == 0 {
			finalMsgs = finalMsgs[:lastIdx]
		}
	}
	return finalMsgs
}

func sanitizeMentions(content interface{}) interface{} {
	switch v := content.(type) {
	case string:
		re := regexp.MustCompile(`@([a-zA-Z0-9_]{5,32})`)
		return re.ReplaceAllString(v, "$1")
	case []ContentBlock:
		var cleanBlocks []ContentBlock
		for _, block := range v {
			if block.Type == "text" {
				re := regexp.MustCompile(`@([a-zA-Z0-9_]{5,32})`)
				block.Text = re.ReplaceAllString(block.Text, "$1")
			}
			cleanBlocks = append(cleanBlocks, block)
		}
		return cleanBlocks
	default:
		return content
	}
}
