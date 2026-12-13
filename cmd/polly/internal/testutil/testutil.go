package testutil

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// RunTestMain runs a package's tests under a fresh HOME directory outside the
// system temp directory (polly refuses a HOME under os.TempDir). Returns the
// exit code after removing the temporary home.
func RunTestMain(m *testing.M, homeOut *string) int {
	if os.Getenv("POLLY_TEST_ONESHOT_ARGS") != "" {
		return m.Run()
	}
	base := os.Getenv("POLLYTOOL_TEST_HOME")
	if base == "" {
		realHome, err := os.UserHomeDir()
		if err != nil {
			panic("resolve home directory: " + err.Error())
		}
		base = realHome
	}
	home, err := os.MkdirTemp(base, ".polly-test-home-*")
	if err != nil {
		panic("create test home: " + err.Error())
	}
	if homeOut != nil {
		*homeOut = home
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	return code
}

func SkipIfWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell tooling or sandboxing")
	}
}

func ArtifactStore(t *testing.T) artifacts.Store {
	t.Helper()
	store := OpenMemoryStore(t, nil)
	return AcquireSession(t, store, "artifacts").ArtifactStore()
}

func OpenMemoryStore(t *testing.T, metadata *sessions.Metadata) sessions.SessionStore {
	t.Helper()
	store, err := sessions.OpenStore(sessions.StoreConfig{
		Mode:            sessions.ModeMemory,
		DefaultMetadata: metadata,
	})
	if err != nil {
		t.Fatalf("open memory session store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func OpenDiskStore(t *testing.T, path string, metadata *sessions.Metadata) sessions.SessionStore {
	t.Helper()
	store, err := sessions.OpenStore(sessions.StoreConfig{
		Mode:            sessions.ModeDisk,
		Path:            path,
		DefaultMetadata: metadata,
	})
	if err != nil {
		t.Fatalf("open disk session store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func AcquireSession(t *testing.T, store sessions.SessionStore, name string) sessions.Session {
	t.Helper()
	session, err := store.Acquire(context.Background(), name, sessions.AcquireOptions{})
	if err != nil {
		t.Fatalf("acquire session %q: %v", name, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func AcquireAutoSession(t *testing.T, store sessions.SessionStore, name string) sessions.Session {
	t.Helper()
	session, err := store.Acquire(context.Background(), name, sessions.AcquireOptions{Auto: true})
	if err != nil {
		t.Fatalf("acquire auto session %q: %v", name, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func SessionHistory(t *testing.T, session sessions.Session) []messages.ChatMessage {
	t.Helper()
	history, err := session.GetHistory(context.Background())
	if err != nil {
		t.Fatalf("get session history: %v", err)
	}
	return history
}

func AddMessage(t *testing.T, session sessions.Session, message messages.ChatMessage) {
	t.Helper()
	if err := session.AddMessage(context.Background(), message); err != nil {
		t.Fatalf("add message: %v", err)
	}
}

func AddMessages(t *testing.T, session sessions.Session, msgs []messages.ChatMessage) {
	t.Helper()
	if err := session.AddMessages(context.Background(), msgs); err != nil {
		t.Fatalf("add messages: %v", err)
	}
}

func StoreExists(t *testing.T, store sessions.SessionStore, name string) bool {
	t.Helper()
	exists, err := store.Exists(context.Background(), name)
	if err != nil {
		t.Fatalf("check session %q existence: %v", name, err)
	}
	return exists
}

func Mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func WriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func WriteImageFixture(t *testing.T, path string, width, height int) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(20 * x), G: uint8(30 * y), B: 180, A: 255})
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func PortablePNGBase64Size(t *testing.T, encodedSize int) string {
	t.Helper()
	if encodedSize%4 != 0 {
		t.Fatalf("encoded PNG fixture size %d is not a base64 quantum", encodedSize)
	}
	path := filepath.Join(t.TempDir(), "portable.png")
	WriteImageFixture(t, path, 2, 2)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const chunkOverhead = 12
	rawSize := encodedSize / 4 * 3
	payloadSize := rawSize - len(original) - chunkOverhead
	if payloadSize < 0 || len(original) < 12 {
		t.Fatalf("encoded PNG fixture size %d is too small", encodedSize)
	}

	chunk := make([]byte, chunkOverhead+payloadSize)
	binary.BigEndian.PutUint32(chunk[:4], uint32(payloadSize))
	copy(chunk[4:8], "ppLy")
	binary.BigEndian.PutUint32(chunk[8+payloadSize:], crc32.ChecksumIEEE(chunk[4:8+payloadSize]))

	raw := make([]byte, 0, rawSize)
	raw = append(raw, original[:len(original)-12]...)
	raw = append(raw, chunk...)
	raw = append(raw, original[len(original)-12:]...)

	encoded := base64.StdEncoding.EncodeToString(raw)
	if len(encoded) != encodedSize {
		t.Fatalf("encoded PNG fixture size = %d, want %d", len(encoded), encodedSize)
	}
	return encoded
}

type PassthroughSandbox struct{}

func (PassthroughSandbox) Wrap(*exec.Cmd) error { return nil }

type CaptureCompletionLLM struct {
	Request  []messages.ChatMessage
	Response messages.ChatMessage
}

func (c *CaptureCompletionLLM) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	c.Request = make([]messages.ChatMessage, len(req.Messages))
	for i, msg := range req.Messages {
		c.Request[i] = msg.Clone()
	}
	input := make(chan messages.ChatMessage, 1)
	input <- c.Response
	close(input)
	return processor.ProcessMessagesToEvents(ctx, input)
}

type CompactTestLLM struct {
	Reply func(context.Context, *llm.CompletionRequest) (messages.ChatMessage, error)
}

func (m *CompactTestLLM) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	response, err := m.Reply(ctx, req)
	if err != nil {
		events := make(chan *messages.StreamEvent, 1)
		events <- &messages.StreamEvent{Type: messages.EventTypeError, Error: err}
		close(events)
		return events
	}
	input := make(chan messages.ChatMessage, 1)
	input <- response
	close(input)
	return processor.ProcessMessagesToEvents(ctx, input)
}

type IntegrationModel func(context.Context, *llm.CompletionRequest) messages.ChatMessage

func (f IntegrationModel) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, p llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	ch := make(chan messages.ChatMessage, 1)
	ch <- f(ctx, req)
	close(ch)
	return p.ProcessMessagesToEvents(ctx, ch)
}

func TurnUsageMessage(in, out int, cost ...float64) messages.ChatMessage {
	msg := messages.ChatMessage{Role: messages.MessageRoleAssistant}
	msg.SetTokenUsage(in, out)
	if len(cost) > 0 {
		msg.SetReportedCost(cost[0])
	}
	return msg
}

type ScriptedStreamLLM struct {
	Responses []messages.ChatMessage
	FailErr   error
	Calls     int
}

func (s *ScriptedStreamLLM) ChatCompletionStream(ctx context.Context, _ *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	idx := s.Calls
	s.Calls++
	if idx < len(s.Responses) {
		input := make(chan messages.ChatMessage, 1)
		input <- s.Responses[idx]
		close(input)
		return processor.ProcessMessagesToEvents(ctx, input)
	}
	events := make(chan *messages.StreamEvent, 1)
	events <- &messages.StreamEvent{Type: messages.EventTypeError, Error: s.FailErr}
	close(events)
	return events
}

func SpawnTestReply(text string) messages.ChatMessage {
	return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: text, StopReason: messages.StopReasonEndTurn}
}
