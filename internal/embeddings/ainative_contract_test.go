package embeddings

// Contract tests for the AINative embeddings endpoint.
//
// Every other test in this package spins up an httptest server that returns
// whatever shape the client already expects. A mock agrees with the code by
// construction, so the suite stayed green while all three of the following were
// broken on the real call path. These tests pin the contract against the live
// API's observed behaviour instead.
//
// Captured from https://api.ainative.studio/api/v1/embeddings:
//
//	# the body this client used to send
//	POST {"texts":["hello world"],"model":"default","normalize":true}
//	-> 422 {"detail":[{"type":"missing","loc":["body","input"],
//	        "msg":"Field required"}],"error_code":"VALIDATION_ERROR"}
//
//	# the OpenAI-compatible body the route actually requires
//	POST {"input":["a","b"]}
//	-> 200 {"object":"list","model":"bge-m3",
//	        "data":[{"object":"embedding","index":0,"embedding":[...1024 floats]},
//	                {"object":"embedding","index":1,"embedding":[...]}],
//	        "usage":{"prompt_tokens":2,"total_tokens":2}}
//
// Note there is no "embeddings" key in the response at all, and the route's
// OpenAPI summary is "Create Embeddings Openai" — it is deliberately
// OpenAI-shaped on both sides.
//
// The endpoint path itself is correct and must not be "fixed". Verified live
// with a control, because this API returns 405 for some nonsense paths and a
// 405 therefore proves nothing on its own:
//
//	GET  /api/v1/embeddings       -> 405   (exists, POST-only)
//	POST /api/v1/embeddings       -> 422   (route ran, rejected the body)
//	GET  /api/v1/embeddings-nope  -> 404   (control)
//	POST /api/v1/embeddings-nope  -> 404   (control)
//
// It is also present in the live OpenAPI schema as POST /api/v1/embeddings.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sourceWithoutComments returns ainative.go with comment lines stripped, so the
// narrative above and in the source cannot satisfy or trip these assertions.
func sourceWithoutComments(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(".", "ainative.go"))
	if err != nil {
		t.Fatalf("read ainative.go: %v", err)
	}
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// TestDefaultEndpointUsesALiveDomain guards the NXDOMAIN regression.
//
// api.ainative.io has never resolved (NXDOMAIN). Because this constant is used
// whenever Config.Endpoint is empty, and the type comment states this client is
// "the ONLY way to get embeddings", every user who did not override the
// endpoint got a bare DNS failure after the full retry budget.
func TestDefaultEndpointUsesALiveDomain(t *testing.T) {
	if strings.Contains(DefaultEmbeddingsEndpoint, "ainative.io") {
		t.Errorf("DefaultEmbeddingsEndpoint points at api.ainative.io, which is NXDOMAIN: %q", DefaultEmbeddingsEndpoint)
	}
	if !strings.Contains(DefaultEmbeddingsEndpoint, "api.ainative.studio") {
		t.Errorf("DefaultEmbeddingsEndpoint should target api.ainative.studio, got %q", DefaultEmbeddingsEndpoint)
	}
	// The path is correct as-is; this pins it so a future "fix" does not move it.
	if !strings.HasSuffix(DefaultEmbeddingsEndpoint, "/api/v1/embeddings") {
		t.Errorf("DefaultEmbeddingsEndpoint should end in /api/v1/embeddings (verified live: POST 422 vs 404 control), got %q", DefaultEmbeddingsEndpoint)
	}
}

func TestNoDeadDomainAnywhereInSource(t *testing.T) {
	if strings.Contains(sourceWithoutComments(t), "ainative.io") {
		t.Error("ainative.go still references the dead ainative.io domain in executable code")
	}
}

// TestEmbedSendsOpenAICompatibleRequestBody asserts on the bytes the client puts
// on the wire. The previous body was rejected with a hard 422 by the real route.
func TestEmbedSendsOpenAICompatibleRequestBody(t *testing.T) {
	var got map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("request body is not valid JSON: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","model":"bge-m3","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`))
	}))
	defer server.Close()

	client, err := NewAINativeEmbeddingsClient(Config{APIKey: "k", Endpoint: server.URL, MaxRetries: 1})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if _, err := client.Embed(context.Background(), []string{"hello world"}, "bge-m3"); err != nil {
		t.Fatalf("Embed: %v", err)
	}

	if _, ok := got["input"]; !ok {
		t.Errorf(`request body has no "input" field; the live route rejects this with 422 "Field required". got keys %v`, keysOf(got))
	}
	if _, ok := got["texts"]; ok {
		t.Errorf(`request body still sends "texts", which the live route ignores; it requires "input". got keys %v`, keysOf(got))
	}

	// "input" accepts a string or an array of strings; an array is correct for a
	// batch client and keeps indices aligned with the response.
	arr, ok := got["input"].([]any)
	if !ok {
		t.Fatalf(`"input" should be an array of strings, got %T`, got["input"])
	}
	if len(arr) != 1 || arr[0] != "hello world" {
		t.Errorf(`"input" should carry the texts verbatim, got %v`, arr)
	}
}

// TestEmbedParsesOpenAIResponseEnvelope is the key regression test. The real
// response has no top-level "embeddings" key, so the old parse silently yielded
// a nil slice with a nil error: callers got zero vectors and no indication of
// failure, which is the worst shape for an embeddings client because downstream
// similarity search just returns nothing relevant.
func TestEmbedParsesOpenAIResponseEnvelope(t *testing.T) {
	// Byte-for-byte the real envelope, truncated to 3 dimensions for legibility.
	const live = `{
	  "object": "list",
	  "model": "bge-m3",
	  "data": [
	    {"object": "embedding", "index": 0, "embedding": [-1.0445362, 0.9576752, -0.7492424]},
	    {"object": "embedding", "index": 1, "embedding": [0.0837390, 0.0505999, -0.1697737]}
	  ],
	  "usage": {"prompt_tokens": 2, "total_tokens": 2}
	}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(live))
	}))
	defer server.Close()

	client, err := NewAINativeEmbeddingsClient(Config{APIKey: "k", Endpoint: server.URL, MaxRetries: 1})
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	result, err := client.Embed(context.Background(), []string{"a", "b"}, "bge-m3")
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}

	if len(result.Embeddings) != 2 {
		t.Fatalf("expected 2 embeddings from a 2-element data array, got %d — the response has no top-level \"embeddings\" key, so reading it yields nil with no error", len(result.Embeddings))
	}
	if len(result.Embeddings[0]) != 3 {
		t.Errorf("expected 3 dimensions in the first vector, got %d", len(result.Embeddings[0]))
	}
	// Ordering must follow data[].index, not array position, and values must be
	// carried through unchanged.
	if result.Embeddings[0][0] != -1.0445362 {
		t.Errorf("first vector's first value should be -1.0445362, got %v", result.Embeddings[0][0])
	}
	if result.Embeddings[1][0] != 0.0837390 {
		t.Errorf("second vector's first value should be 0.0837390, got %v", result.Embeddings[1][0])
	}
	if result.Model != "bge-m3" {
		t.Errorf(`Model should come from the response, got %q`, result.Model)
	}
	if result.TotalTokens != 2 {
		t.Errorf("TotalTokens should read usage.total_tokens, got %d", result.TotalTokens)
	}
}

// TestEmbedRespectsDataIndex pins that out-of-order data entries are placed by
// their declared index rather than their array position.
func TestEmbedRespectsDataIndex(t *testing.T) {
	const outOfOrder = `{"object":"list","model":"bge-m3","data":[
	  {"object":"embedding","index":1,"embedding":[9.0]},
	  {"object":"embedding","index":0,"embedding":[1.0]}
	],"usage":{"prompt_tokens":2,"total_tokens":2}}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(outOfOrder))
	}))
	defer server.Close()

	client, _ := NewAINativeEmbeddingsClient(Config{APIKey: "k", Endpoint: server.URL, MaxRetries: 1})
	result, err := client.Embed(context.Background(), []string{"first", "second"}, "")
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(result.Embeddings) != 2 {
		t.Fatalf("expected 2 embeddings, got %d", len(result.Embeddings))
	}
	if result.Embeddings[0][0] != 1.0 {
		t.Errorf("index 0 should hold 1.0 regardless of array order, got %v", result.Embeddings[0][0])
	}
	if result.Embeddings[1][0] != 9.0 {
		t.Errorf("index 1 should hold 9.0 regardless of array order, got %v", result.Embeddings[1][0])
	}
}

// TestEmbedDoesNotInventVectors is the companion guard: an empty data array must
// stay empty. A fix that fabricates placeholder vectors to make the above pass
// would be worse than the bug.
func TestEmbedDoesNotInventVectors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"object":"list","model":"bge-m3","data":[],"usage":{"prompt_tokens":0,"total_tokens":0}}`))
	}))
	defer server.Close()

	client, _ := NewAINativeEmbeddingsClient(Config{APIKey: "k", Endpoint: server.URL, MaxRetries: 1})
	result, err := client.Embed(context.Background(), []string{"x"}, "")
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(result.Embeddings) != 0 {
		t.Errorf("an empty data array must produce no vectors, got %d", len(result.Embeddings))
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
