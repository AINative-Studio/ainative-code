package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/AINative-studio/ainative-code/internal/logger"
)

const (
	// DefaultEmbeddingsEndpoint is the default AINative platform embeddings API endpoint.
	//
	// The host was api.ainative.io, which has never resolved (NXDOMAIN). This
	// value is used whenever Config.Endpoint is empty, and this client is the
	// only embeddings path, so every caller that did not override the endpoint
	// failed with a bare DNS error after exhausting the retry budget.
	//
	// The /api/v1/embeddings path is correct and verified live against a control
	// (POST returns 422 — the route ran and rejected the body — versus 404/404
	// for a nonsense sibling), and it is present in the published OpenAPI
	// schema as "Create Embeddings Openai".
	DefaultEmbeddingsEndpoint = "https://api.ainative.studio/api/v1/embeddings"

	// DefaultTimeout for embeddings requests
	DefaultTimeout = 30 * time.Second

	// MaxBatchSize is the maximum number of texts to embed in a single request
	MaxBatchSize = 100
)

// AINativeEmbeddingsClient provides access to AINative platform embeddings API
// This is the ONLY way to get embeddings - we do NOT use OpenAI embeddings endpoints
type AINativeEmbeddingsClient struct {
	apiKey     string
	endpoint   string
	httpClient *http.Client
	logger     logger.LoggerInterface
	maxRetries int
	retryDelay time.Duration
}

// Config contains configuration for the AINative embeddings client
type Config struct {
	APIKey     string                 // Required: AINative API key
	Endpoint   string                 // Optional: Custom endpoint (defaults to DefaultEmbeddingsEndpoint)
	HTTPClient *http.Client           // Optional: Custom HTTP client
	Logger     logger.LoggerInterface // Optional: Logger for debugging
	MaxRetries int                    // Optional: Max retry attempts (default: 3)
	RetryDelay time.Duration          // Optional: Delay between retries (default: 1s)
}

// embeddingRequest represents a request to the embeddings API.
//
// The endpoint is OpenAI-compatible and requires "input" — it previously sent
// "texts"/"model"/"normalize", which the route rejected outright:
//
//	422 {"detail":[{"type":"missing","loc":["body","input"],
//	     "msg":"Field required"}],"error_code":"VALIDATION_ERROR"}
//
// "input" accepts a string or an array of strings; an array is used so batch
// calls keep their indices aligned with the response. There is no "normalize"
// parameter on this route, so that flag was dropped rather than renamed —
// claiming to normalize while the server ignores the request would be worse
// than not offering it.
type embeddingRequest struct {
	Input []string `json:"input"`           // Texts to embed (OpenAI-compatible)
	Model string   `json:"model,omitempty"` // Optional embedding model
}

// embeddingResponse represents a response from the embeddings API.
//
// The response is OpenAI-shaped and has no top-level "embeddings" key:
//
//	{"object":"list","model":"bge-m3",
//	 "data":[{"object":"embedding","index":0,"embedding":[...]}],
//	 "usage":{"prompt_tokens":2,"total_tokens":2}}
//
// Reading "embeddings" therefore unmarshalled to a nil slice and returned it
// with a nil error — callers got zero vectors and no signal that anything had
// failed, which downstream reads as "nothing relevant found" rather than as a
// bug.
type embeddingResponse struct {
	Object string `json:"object"`
	Model  string `json:"model"` // Model used
	Data   []struct {
		Object    string    `json:"object"`
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Usage struct {
		PromptTokens int `json:"prompt_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
}

// vectors returns the embeddings ordered by their declared index.
//
// The API documents an "index" field per entry, so array position is not
// treated as authoritative. Entries with an out-of-range or duplicate index
// fall back to append order rather than being silently dropped.
func (r *embeddingResponse) vectors() [][]float32 {
	out := make([][]float32, len(r.Data))
	var overflow [][]float32
	for _, item := range r.Data {
		if item.Index >= 0 && item.Index < len(out) && out[item.Index] == nil {
			out[item.Index] = item.Embedding
			continue
		}
		overflow = append(overflow, item.Embedding)
	}
	// Fill any gaps left by bad indices, preserving the order they arrived in.
	for i := range out {
		if out[i] == nil && len(overflow) > 0 {
			out[i] = overflow[0]
			overflow = overflow[1:]
		}
	}
	return append(out, overflow...)
}

// EmbeddingError represents an error from the embeddings API
type embeddingError struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

// EmbeddingResult contains the results of an embedding operation
type EmbeddingResult struct {
	Embeddings  [][]float32 // Vector embeddings (one per input text)
	Model       string      // Model used for embedding
	TotalTokens int         // Total tokens processed
}

// NewAINativeEmbeddingsClient creates a new AINative embeddings client
func NewAINativeEmbeddingsClient(config Config) (*AINativeEmbeddingsClient, error) {
	if config.APIKey == "" {
		return nil, fmt.Errorf("AINative API key is required for embeddings")
	}

	endpoint := config.Endpoint
	if endpoint == "" {
		endpoint = DefaultEmbeddingsEndpoint
	}

	httpClient := config.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: DefaultTimeout,
		}
	}

	maxRetries := config.MaxRetries
	if maxRetries == 0 {
		maxRetries = 3
	}

	retryDelay := config.RetryDelay
	if retryDelay == 0 {
		retryDelay = 1 * time.Second
	}

	return &AINativeEmbeddingsClient{
		apiKey:     config.APIKey,
		endpoint:   endpoint,
		httpClient: httpClient,
		logger:     config.Logger,
		maxRetries: maxRetries,
		retryDelay: retryDelay,
	}, nil
}

// Embed generates embeddings for the given texts using AINative platform API
// This is the primary method for obtaining vector embeddings
func (c *AINativeEmbeddingsClient) Embed(ctx context.Context, texts []string, model string) (*EmbeddingResult, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("at least one text is required")
	}

	if len(texts) > MaxBatchSize {
		return nil, fmt.Errorf("batch size exceeds maximum of %d", MaxBatchSize)
	}

	// An empty model is left empty and omitted from the payload so the server
	// chooses (currently bge-m3). It used to be rewritten to the literal
	// "default", which is not a real model name — the API rejects it exactly as
	// it rejects a nonsense value:
	//
	//   {"detail":"Unknown embedding model 'default'. Known models: [...]"}
	//
	// So the fallback meant to make the model optional in fact guaranteed a
	// failure whenever the caller omitted one.

	// Build request
	reqBody := embeddingRequest{
		Input: texts,
		Model: model,
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Execute with retries
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			// Wait before retry
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(c.retryDelay * time.Duration(attempt)):
			}

			if c.logger != nil {
				c.logger.Debug(fmt.Sprintf("Retrying embeddings request (attempt %d/%d)", attempt, c.maxRetries))
			}
		}

		result, err := c.doRequest(ctx, jsonBody)
		if err == nil {
			return result, nil
		}

		lastErr = err

		// Don't retry on client errors (400-499 except 429)
		if apiErr, ok := err.(*EmbeddingAPIError); ok {
			if apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != 429 {
				return nil, err
			}
		}
	}

	return nil, fmt.Errorf("embeddings request failed after %d retries: %w", c.maxRetries, lastErr)
}

// doRequest executes a single embeddings API request
func (c *AINativeEmbeddingsClient) doRequest(ctx context.Context, jsonBody []byte) (*EmbeddingResult, error) {
	// Create request
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))
	req.Header.Set("User-Agent", "AINative-Code/1.0")

	// Execute request
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// Read response body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	// Handle non-200 responses
	if resp.StatusCode != http.StatusOK {
		return nil, c.parseError(resp.StatusCode, body)
	}

	// Parse success response
	var apiResp embeddingResponse
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	return &EmbeddingResult{
		Embeddings:  apiResp.vectors(),
		Model:       apiResp.Model,
		TotalTokens: apiResp.Usage.TotalTokens,
	}, nil
}

// parseError parses an error response from the API
func (c *AINativeEmbeddingsClient) parseError(statusCode int, body []byte) error {
	var apiErr embeddingError
	if err := json.Unmarshal(body, &apiErr); err != nil {
		// Can't parse error, return generic error
		return &EmbeddingAPIError{
			StatusCode: statusCode,
			Message:    string(body),
			Type:       "unknown",
		}
	}

	return &EmbeddingAPIError{
		StatusCode: statusCode,
		Message:    apiErr.Error.Message,
		Type:       apiErr.Error.Type,
		Code:       apiErr.Error.Code,
	}
}

// EmbeddingAPIError represents an error from the embeddings API
type EmbeddingAPIError struct {
	StatusCode int
	Message    string
	Type       string
	Code       string
}

func (e *EmbeddingAPIError) Error() string {
	return fmt.Sprintf("embeddings API error (status %d): %s", e.StatusCode, e.Message)
}

// IsAuthenticationError returns true if the error is due to authentication failure
func (e *EmbeddingAPIError) IsAuthenticationError() bool {
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
}

// IsRateLimitError returns true if the error is due to rate limiting
func (e *EmbeddingAPIError) IsRateLimitError() bool {
	return e.StatusCode == http.StatusTooManyRequests
}

// IsQuotaExceededError returns true if the error is due to quota exhaustion
func (e *EmbeddingAPIError) IsQuotaExceededError() bool {
	return e.Type == "quota_exceeded" || e.Code == "quota_exceeded"
}

// Close releases any resources held by the client
func (c *AINativeEmbeddingsClient) Close() error {
	c.httpClient.CloseIdleConnections()
	return nil
}
