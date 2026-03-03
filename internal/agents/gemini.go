// gemini.go implements the Agent interface for Gemini CLI.
package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// GeminiAgent spawns Gemini CLI for task execution.
type GeminiAgent struct {
	binaryPath   string        // Path to gemini binary (default: "gemini")
	timeout      time.Duration // Default timeout
	runner       CommandRunner // Command executor (for testing)
	approvalMode string        // Approval mode: default, auto_edit, yolo
	model        string        // Model to use (e.g., "gemini-2.5-pro")
}

// GeminiOption configures a GeminiAgent.
type GeminiOption func(*GeminiAgent)

// WithGeminiBinaryPath sets a custom path to the gemini binary.
func WithGeminiBinaryPath(path string) GeminiOption {
	return func(a *GeminiAgent) {
		a.binaryPath = path
	}
}

// WithGeminiDefaultTimeout sets the default execution timeout.
func WithGeminiDefaultTimeout(d time.Duration) GeminiOption {
	return func(a *GeminiAgent) {
		a.timeout = d
	}
}

// WithApprovalMode sets the approval mode for tool execution.
func WithApprovalMode(mode string) GeminiOption {
	return func(a *GeminiAgent) {
		a.approvalMode = mode
	}
}

// WithGeminiModel sets the model to use.
func WithGeminiModel(model string) GeminiOption {
	return func(a *GeminiAgent) {
		a.model = model
	}
}

// NewGeminiAgent creates a Gemini CLI agent.
func NewGeminiAgent(opts ...GeminiOption) *GeminiAgent {
	a := &GeminiAgent{
		binaryPath:   "gemini",
		timeout:      DefaultTimeout,
		runner:       &ExecRunner{},
		approvalMode: "yolo", // Default to yolo for autonomous operation
		model:        "gemini-3.1-pro-preview",
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// Name returns "gemini".
func (a *GeminiAgent) Name() string {
	return "gemini"
}

// Execute runs gemini with the given prompt.
func (a *GeminiAgent) Execute(ctx context.Context, opts ExecuteOptions) (*ExecuteResult, error) {
	start := time.Now()

	// Determine timeout
	timeout := a.timeout
	if opts.Timeout > 0 {
		timeout = opts.Timeout
	}

	// Create context with timeout
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Build command args for one-shot mode
	// gemini "prompt" --output-format json --approval-mode yolo
	args := []string{}

	// Add prompt as positional argument
	if opts.Prompt != "" {
		args = append(args, opts.Prompt)
	}

	// Add flags
	args = append(args, "--output-format", "json")
	args = append(args, "--approval-mode", a.approvalMode)
	if a.model != "" {
		args = append(args, "--model", a.model)
	}

	// Build stdin content from files if provided
	var stdinContent string
	if len(opts.Files) > 0 {
		var err error
		stdinContent, err = a.buildFileContext(opts.Files)
		if err != nil {
			return &ExecuteResult{
				Error:    fmt.Sprintf("building file context: %v", err),
				Duration: time.Since(start),
			}, err
		}
	}

	// Run command
	stdout, stderr, exitCode, err := a.runner.Run(ctx, a.binaryPath, args, opts.WorkDir, stdinContent)

	result := &ExecuteResult{
		Output:   stdout,
		ExitCode: exitCode,
		Duration: time.Since(start),
	}

	// Check for context timeout
	if ctx.Err() == context.DeadlineExceeded {
		result.Error = fmt.Sprintf("timeout after %v", timeout)
		if stderr != "" {
			result.Error = fmt.Sprintf("timeout after %v; stderr: %s", timeout, truncate(stderr, 2000))
		}
		if stdout != "" {
			result.Output = stdout
		}
		result.ExitCode = -1
		return result, ctx.Err()
	}

	// Check for other errors
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
			result.Error = stderr
		} else {
			result.Error = err.Error()
			if stderr != "" {
				result.Error = fmt.Sprintf("%s; stderr: %s", err.Error(), truncate(stderr, 2000))
			}
		}
		return result, err
	}

	// Try to parse JSON output
	result.JSON = a.extractJSON([]byte(stdout))

	return result, nil
}

// ExecuteWithFiles runs gemini with file context included.
func (a *GeminiAgent) ExecuteWithFiles(ctx context.Context, prompt string, files []string, workDir string) (*ExecuteResult, error) {
	return a.Execute(ctx, ExecuteOptions{
		Prompt:  prompt,
		Files:   files,
		WorkDir: workDir,
	})
}

// buildFileContext reads files and builds context for stdin.
func (a *GeminiAgent) buildFileContext(files []string) (string, error) {
	var content strings.Builder

	for _, file := range files {
		data, err := exec.Command("cat", file).Output()
		if err != nil {
			continue // Skip files that can't be read
		}
		relPath, _ := filepath.Rel(".", file)
		content.WriteString(fmt.Sprintf("\n--- %s ---\n%s\n", relPath, string(data)))
	}

	return content.String(), nil
}

// extractJSON attempts to extract JSON from the output.
// Gemini outputs JSON in various formats, so we try to parse the whole thing
// or find JSON blocks.
func (a *GeminiAgent) extractJSON(output []byte) []byte {
	// Try parsing the entire output as JSON
	var jsonObj map[string]interface{}
	if err := json.Unmarshal(output, &jsonObj); err == nil {
		return output
	}

	// Try to find JSON in the output (looking for {...} blocks)
	// This is a simplified approach - may need refinement based on actual Gemini output
	str := string(output)
	start := strings.Index(str, "{")
	if start == -1 {
		return nil
	}

	// Find matching closing brace
	depth := 0
	end := -1
	for i := start; i < len(str); i++ {
		if str[i] == '{' {
			depth++
		} else if str[i] == '}' {
			depth--
			if depth == 0 {
				end = i + 1
				break
			}
		}
	}

	if end > start {
		jsonStr := str[start:end]
		if err := json.Unmarshal([]byte(jsonStr), &jsonObj); err == nil {
			return []byte(jsonStr)
		}
	}

	return nil
}

// GeminiUsage represents Gemini CLI usage statistics.
// Based on gemini /stats command output.
type GeminiUsage struct {
	SessionID    string    `json:"session_id"`
	Model        string    `json:"model"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	Duration     float64   `json:"duration_seconds"`
	Timestamp    time.Time `json:"timestamp"`
}

// Available checks if the gemini binary is available in PATH.
func (a *GeminiAgent) Available() bool {
	_, err := exec.LookPath(a.binaryPath)
	return err == nil
}

// Version returns the gemini CLI version.
func (a *GeminiAgent) Version() (string, error) {
	cmd := exec.Command(a.binaryPath, "--version")
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("getting version: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// ParseUsage parses Gemini usage from session or stats output.
func ParseUsage(output string) (*GeminiUsage, error) {
	var usage GeminiUsage
	if err := json.Unmarshal([]byte(output), &usage); err != nil {
		return nil, fmt.Errorf("parsing gemini usage: %w", err)
	}
	return &usage, nil
}

// GetSessionUsage reads usage from a Gemini session file.
func GetSessionUsage(sessionPath string) (*GeminiUsage, error) {
	data, err := exec.Command("cat", sessionPath).Output()
	if err != nil {
		return nil, fmt.Errorf("reading session: %w", err)
	}

	return ParseUsage(string(data))
}
