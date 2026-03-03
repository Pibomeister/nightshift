// gemini.go implements the Provider interface for Google Gemini CLI.
package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Gemini wraps the Gemini CLI as a provider.
type Gemini struct {
	dataPath              string // Path to gemini data directory (default: ~/.gemini)
	mu                    sync.RWMutex
	lastUsedPercentSource string
}

// GeminiStats represents usage stats from Gemini CLI.
type GeminiStats struct {
	Usage *GeminiUsage `json:"usage,omitempty"`
}

// GeminiUsage holds token usage information.
type GeminiUsage struct {
	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
	TotalTokens  int64 `json:"total_tokens,omitempty"`
}

// NewGemini creates a Gemini provider.
func NewGemini() *Gemini {
	home, _ := os.UserHomeDir()
	return &Gemini{
		dataPath: filepath.Join(home, ".gemini"),
	}
}

// NewGeminiWithPath creates a Gemini provider with a custom data path.
func NewGeminiWithPath(dataPath string) *Gemini {
	return &Gemini{
		dataPath: dataPath,
	}
}

// Name returns "gemini".
func (g *Gemini) Name() string {
	return "gemini"
}

// Execute runs a task via Gemini CLI.
func (g *Gemini) Execute(ctx context.Context, task Task) (Result, error) {
	// TODO: Implement - spawn gemini CLI process
	return Result{}, nil
}

// Cost returns Gemini's token pricing (cents per 1K tokens).
// Based on Gemini 2.0 Flash pricing.
func (g *Gemini) Cost() (inputCents, outputCents int64) {
	// Gemini 2.0 Flash: $0.075/M input, $0.30/M output
	// Per 1K: 0.0075 cents input, 0.03 cents output
	// Using hundredths of a cent: 0.75 and 3.0
	return 1, 3 // per 1K tokens - very cheap
}

// DataPath returns the configured data path.
func (g *Gemini) DataPath() string {
	return g.dataPath
}

// GetStats runs `gemini /stats` to get current usage.
func (g *Gemini) GetStats() (*GeminiStats, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "gemini", "/stats")
	cmd.Dir = g.dataPath

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// If command fails, return empty stats rather than error
		// This allows nightshift to work even if gemini hasn't been used yet
		return &GeminiStats{}, nil
	}

	var stats GeminiStats
	if err := json.Unmarshal(stdout.Bytes(), &stats); err != nil {
		return &GeminiStats{}, nil
	}

	return &stats, nil
}

// GetUsedPercent calculates the used percentage based on mode and budget.
// mode: "daily" or "weekly"
// weeklyBudget: total weekly token budget
func (g *Gemini) GetUsedPercent(mode string, weeklyBudget int64) (float64, error) {
	if weeklyBudget <= 0 {
		g.setLastUsedPercentSource("")
		return 0, fmt.Errorf("invalid weekly budget: %d", weeklyBudget)
	}

	// Try to get stats from gemini CLI
	stats, err := g.GetStats()
	if err != nil {
		g.setLastUsedPercentSource("")
		// If we can't get stats, return 0 (no usage)
		return 0, nil
	}

	var usage int64
	if stats.Usage != nil {
		usage = stats.Usage.TotalTokens
	}

	switch mode {
	case "daily":
		g.setLastUsedPercentSource("cli-stats")
		dailyBudget := weeklyBudget / 7
		if dailyBudget <= 0 {
			return 0, nil
		}
		return float64(usage) / float64(dailyBudget) * 100, nil

	case "weekly":
		g.setLastUsedPercentSource("cli-stats")
		return float64(usage) / float64(weeklyBudget) * 100, nil

	default:
		g.setLastUsedPercentSource("")
		return 0, fmt.Errorf("invalid mode: %s (must be 'daily' or 'weekly')", mode)
	}
}

// LastUsedPercentSource reports where the last GetUsedPercent call sourced data.
func (g *Gemini) LastUsedPercentSource() string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.lastUsedPercentSource
}

func (g *Gemini) setLastUsedPercentSource(source string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastUsedPercentSource = source
}

// GetTodayUsage returns today's total token usage.
func (g *Gemini) GetTodayUsage() (int64, error) {
	stats, err := g.GetStats()
	if err != nil || stats == nil || stats.Usage == nil {
		return 0, nil
	}
	return stats.Usage.TotalTokens, nil
}

// GetWeeklyUsage returns total token usage for the last 7 days.
// Note: Gemini CLI doesn't have built-in weekly tracking, so we return today's
// usage as an approximation. For accurate weekly tracking, you'd need to
// parse session logs or use Gemini's API.
func (g *Gemini) GetWeeklyUsage() (int64, error) {
	// For now, return today's usage as approximation
	// TODO: Implement proper weekly tracking by parsing Gemini session logs
	return g.GetTodayUsage()
}

// ListSessionFiles finds session files under the gemini data directory.
func (g *Gemini) ListSessionFiles() ([]string, error) {
	sessionsDir := filepath.Join(g.dataPath, "sessions")
	var sessions []string

	// Check if directory exists
	if _, err := os.Stat(sessionsDir); os.IsNotExist(err) {
		return nil, nil
	}

	err := filepath.WalkDir(sessionsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsPermission(err) {
				return nil
			}
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".jsonl") {
			sessions = append(sessions, path)
		}
		return nil
	})

	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return sessions, nil
}

// ScanTodayTokens scans session files for today's token usage.
func (g *Gemini) ScanTodayTokens() (int64, error) {
	sessions, err := g.ListSessionFiles()
	if err != nil || len(sessions) == 0 {
		return 0, nil
	}

	today := time.Now().Format("2006-01-02")
	var total int64

	for _, session := range sessions {
		usage, err := g.parseSessionTokens(session, today)
		if err != nil {
			continue
		}
		total += usage
	}

	return total, nil
}

// parseSessionTokens reads a session file and extracts token usage.
func (g *Gemini) parseSessionTokens(path string, cutoffDate string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()

	var total int64
	reader := bufio.NewReaderSize(file, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimRight(line, "\r\n")
			if len(line) > 0 {
				// Try to parse as gemini session entry
				var entry map[string]interface{}
				if jsonErr := json.Unmarshal(line, &entry); jsonErr == nil {
					// Extract usage if present
					if usage, ok := entry["usage"].(map[string]interface{}); ok {
						if totalTokens, ok := usage["total_tokens"].(float64); ok {
							total += int64(totalTokens)
						}
					}
				}
			}
		}
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			return 0, err
		}
	}

	return total, nil
}
