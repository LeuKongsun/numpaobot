package search

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// BraveSearchResponse matches the Brave Search API JSON response format
type BraveSearchResponse struct {
	Web struct {
		Results []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
		} `json:"results"`
	} `json:"web"`
}

// Simple HTML text extractor
func ExtractTextFromHTML(htmlContent string) string {
	// Remove script tags and their content
	reScript := regexp.MustCompile(`(?s)<script.*?>.*?</script>`)
	htmlContent = reScript.ReplaceAllString(htmlContent, "")

	// Remove style tags and their content
	reStyle := regexp.MustCompile(`(?s)<style.*?>.*?</style>`)
	htmlContent = reStyle.ReplaceAllString(htmlContent, "")

	// Remove all other HTML tags
	reTags := regexp.MustCompile(`<[^>]*>`)
	text := reTags.ReplaceAllString(htmlContent, " ")

	// Replace multiple spaces/newlines with single space
	reSpaces := regexp.MustCompile(`\s+`)
	text = reSpaces.ReplaceAllString(text, " ")

	return strings.TrimSpace(text)
}

// Fetches webpage text content (max 3000 chars)
func FetchWebpageText(urlStr string) (string, error) {
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest("GET", urlStr, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1024*100)) // limit to 100KB download
	if err != nil {
		return "", err
	}

	rawText := ExtractTextFromHTML(string(bodyBytes))
	if len(rawText) > 3000 {
		rawText = rawText[:3000] + "..."
	}
	return rawText, nil
}

// Performs a Brave search
func SearchWeb(query string) (string, error) {
	apiKey := os.Getenv("BRAVE_API_KEY")
	if apiKey == "" {
		return "", fmt.Errorf("BRAVE_API_KEY is not set")
	}

	escapedQuery := url.QueryEscape(query)
	apiURL := fmt.Sprintf("https://api.search.brave.com/res/v1/web/search?q=%s", escapedQuery)

	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return "", fmt.Errorf("Brave search request creation error: %w", err)
	}
	req.Header.Set("X-Subscription-Token", apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Brave search API request error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("Brave search API returned status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var braveResp BraveSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&braveResp); err != nil {
		return "", fmt.Errorf("Brave search decode error: %w", err)
	}

	results := braveResp.Web.Results
	if len(results) == 0 {
		return "No web search results found.", nil
	}

	var sb strings.Builder
	sb.WriteString("Web Search Results:\n")

	limit := len(results)
	if limit > 5 {
		limit = 5
	}

	for i := 0; i < limit; i++ {
		res := results[i]
		sb.WriteString(fmt.Sprintf("- Title: %s\n  URL: %s\n  Snippet: %s\n\n", res.Title, res.URL, res.Description))
	}

	return sb.String(), nil
}
