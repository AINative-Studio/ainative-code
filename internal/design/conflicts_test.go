package design

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sampleConflict() Conflict {
	return Conflict{
		TokenName: "color-primary",
		LocalToken: &Token{
			Name:  "color-primary",
			Type:  TokenTypeColor,
			Value: "#111111",
		},
		RemoteToken: &Token{
			Name:  "color-primary",
			Type:  TokenTypeColor,
			Value: "#222222",
		},
		ConflictType: ConflictTypeBothModified,
	}
}

func TestConflictResolver_ResolveWithNewest(t *testing.T) {
	r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionNewest})
	conflict := sampleConflict()

	resolution := r.Resolve(conflict)

	assert.Equal(t, ConflictResolutionNewest, resolution.Strategy)
	assert.Equal(t, conflict.RemoteToken, resolution.SelectedToken)
	assert.NotEmpty(t, resolution.Reason)
}

func TestConflictResolver_ResolveWithPrompt_NonInteractiveFallsBackToRemote(t *testing.T) {
	r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionPrompt, Interactive: false})
	conflict := sampleConflict()

	resolution := r.Resolve(conflict)

	// resolveWithRemote hardcodes Strategy: ConflictResolutionRemote on its
	// own ConflictResolution, so a non-interactive prompt fallback reports
	// "remote", not "prompt" -- this documents that real fallback behavior.
	assert.Equal(t, ConflictResolutionRemote, resolution.Strategy)
	assert.Equal(t, conflict.RemoteToken, resolution.SelectedToken)
}

func TestConflictResolver_ResolveWithPrompt_Interactive(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "choice 1 selects local", stdin: "1\n"},
		{name: "choice 2 selects remote", stdin: "2\n"},
		{name: "choice 3 skips", stdin: "3\n"},
		{name: "invalid choice falls back to remote", stdin: "9\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionPrompt, Interactive: true})
			conflict := sampleConflict()

			restoreStdin := redirectStdin(t, tt.stdin)
			defer restoreStdin()
			restoreStdout := silenceStdout(t)
			defer restoreStdout()

			resolution := r.Resolve(conflict)

			switch tt.stdin {
			case "1\n":
				assert.Equal(t, ConflictResolutionPrompt, resolution.Strategy)
				assert.Equal(t, conflict.LocalToken, resolution.SelectedToken)
			case "2\n":
				assert.Equal(t, ConflictResolutionPrompt, resolution.Strategy)
				assert.Equal(t, conflict.RemoteToken, resolution.SelectedToken)
			case "3\n":
				assert.Equal(t, ConflictResolutionPrompt, resolution.Strategy)
				assert.Nil(t, resolution.SelectedToken)
			case "9\n":
				// Falls through to resolveWithRemote, same as the
				// non-interactive case -- reports "remote", not "prompt".
				assert.Equal(t, ConflictResolutionRemote, resolution.Strategy)
				assert.Equal(t, conflict.RemoteToken, resolution.SelectedToken)
			}
		})
	}
}

func TestConflictResolver_ResolveWithMerge_SameValueMergesMetadata(t *testing.T) {
	r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionMerge})
	conflict := Conflict{
		TokenName: "spacing-sm",
		LocalToken: &Token{
			Name:     "spacing-sm",
			Type:     TokenTypeSpacing,
			Value:    "4px",
			Metadata: map[string]string{"source": "local"},
		},
		RemoteToken: &Token{
			Name:        "spacing-sm",
			Type:        TokenTypeSpacing,
			Value:       "4px",
			Category:    "layout",
			Description: "small spacing unit",
			Metadata:    map[string]string{"owner": "design-team"},
		},
		ConflictType: ConflictTypeBothModified,
	}

	resolution := r.Resolve(conflict)

	require.NotNil(t, resolution.SelectedToken)
	assert.Equal(t, ConflictResolutionMerge, resolution.Strategy)
	assert.Equal(t, "layout", resolution.SelectedToken.Category, "empty local category should take remote's")
	assert.Equal(t, "small spacing unit", resolution.SelectedToken.Description, "empty local description should take remote's")
	assert.Equal(t, "local", resolution.SelectedToken.Metadata["source"], "local metadata keys must survive the merge")
	assert.Equal(t, "design-team", resolution.SelectedToken.Metadata["owner"], "remote metadata keys must be merged in")
}

func TestConflictResolver_ResolveWithMerge_DifferentValuesFallsBackToRemote(t *testing.T) {
	r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionMerge})
	conflict := sampleConflict() // local "#111111" != remote "#222222"

	resolution := r.Resolve(conflict)

	assert.Equal(t, ConflictResolutionMerge, resolution.Strategy)
	assert.Equal(t, conflict.RemoteToken, resolution.SelectedToken)
}

func TestConflictResolver_ResolveAll(t *testing.T) {
	r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionRemote})
	conflicts := []Conflict{sampleConflict(), sampleConflict(), sampleConflict()}

	resolutions := r.ResolveAll(conflicts)

	require.Len(t, resolutions, 3)
	for _, res := range resolutions {
		assert.Equal(t, ConflictResolutionRemote, res.Strategy)
	}
}

func TestConflictResolver_ResolveAll_Empty(t *testing.T) {
	r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionRemote})

	resolutions := r.ResolveAll([]Conflict{})

	assert.Empty(t, resolutions)
}

func TestConflictResolver_UnknownStrategyDefaultsToRemote(t *testing.T) {
	r := NewConflictResolver(ConflictResolverConfig{Strategy: ConflictResolutionStrategy("not-a-real-strategy")})
	conflict := sampleConflict()

	resolution := r.Resolve(conflict)

	assert.Equal(t, conflict.RemoteToken, resolution.SelectedToken)
}

func TestPrintConflictSummary(t *testing.T) {
	t.Run("empty conflicts prints nothing", func(t *testing.T) {
		out := captureStdout(t, func() {
			PrintConflictSummary(nil)
		})
		assert.Empty(t, out)
	})

	t.Run("prints pending and resolved conflicts", func(t *testing.T) {
		resolved := sampleConflict()
		resolved.Resolution = &ConflictResolution{
			Strategy: ConflictResolutionRemote,
			Reason:   "Preferred remote version as per strategy",
		}
		pending := sampleConflict()
		pending.TokenName = "spacing-lg"

		out := captureStdout(t, func() {
			PrintConflictSummary([]Conflict{resolved, pending})
		})

		assert.Contains(t, out, "Total conflicts: 2")
		assert.Contains(t, out, "color-primary")
		assert.Contains(t, out, "Preferred remote version as per strategy")
		assert.Contains(t, out, "spacing-lg")
		assert.Contains(t, out, "Pending")
	})
}

// redirectStdin replaces os.Stdin with a pipe pre-loaded with the given
// input, for testing code that reads interactively (bufio.NewReader(os.Stdin)).
// Returns a func that restores the original os.Stdin.
func redirectStdin(t *testing.T, input string) func() {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString(input)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	original := os.Stdin
	os.Stdin = r
	return func() {
		os.Stdin = original
		r.Close()
	}
}

// silenceStdout redirects os.Stdout to a pipe that's drained in the
// background, so a test exercising a function that prints interactive
// prompts doesn't spam the real test output. Returns a restore func.
func silenceStdout(t *testing.T) func() {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	original := os.Stdout
	os.Stdout = w
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, r)
		close(done)
	}()
	return func() {
		os.Stdout = original
		w.Close()
		<-done
		r.Close()
	}
}

// captureStdout redirects os.Stdout for the duration of fn and returns
// everything written to it.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	original := os.Stdout
	os.Stdout = w

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()

	fn()

	os.Stdout = original
	w.Close()
	<-done
	r.Close()
	return buf.String()
}
