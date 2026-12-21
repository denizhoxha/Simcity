package inbox_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"corridor/inbox"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

func hub(t *testing.T, dir string) *world.Hub {
	t.Helper()
	h, _, err := world.BootstrapSession(context.Background(), world.BootstrapOptions{
		DataDir:        dir,
		SessionID:      "inbox-test",
		Topic:          "inbox",
		Agents:         []string{"Ada", "Bo"},
		PrivateChannel: true,
		Humans:         []types.HumanSeat{{Name: "Anna Berger"}},
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// put writes an action file the way the app does: a hidden temporary
// name, then a rename into place.
func put(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	tmp := filepath.Join(dir, "."+name+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

func say(id, text string) []byte {
	data, _ := json.Marshal(map[string]any{"id": id, "action": "say", "text": text})
	return data
}

func waitFor(t *testing.T, path string) types.HumanActionResult {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			var res types.HumanActionResult
			if err := json.Unmarshal(data, &res); err != nil {
				t.Fatal(err)
			}
			return res
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no result at %s", path)
	return types.HumanActionResult{}
}

func messages(t *testing.T, h *world.Hub) []string {
	t.Helper()
	evs, err := h.ListEventsAfter(context.Background(), "Ada", types.StreamPublic, -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.EventType == types.EventMessage {
			var pl types.MessagePayload
			_ = json.Unmarshal(ev.Payload, &pl)
			out = append(out, ev.Actor+": "+pl.Text)
		}
	}
	return out
}

func TestWatcherAppliesAndRejects(t *testing.T) {
	dir := t.TempDir()
	h := hub(t, dir)
	w := inbox.New(h, "Anna Berger")
	// A file written while the engine was not running.
	if err := os.MkdirAll(w.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, w.Dir, "001.json", say("001", "I was here before you started."))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()

	if res := waitFor(t, filepath.Join(w.Dir, inbox.DoneDir, "001.json")); res.Status != "applied" || len(res.EventIDs) != 1 {
		t.Fatalf("startup scan result = %+v", res)
	}
	// A file written while watching.
	put(t, w.Dir, "002.json", say("002", "And now live."))
	if res := waitFor(t, filepath.Join(w.Dir, inbox.DoneDir, "002.json")); res.Status != "applied" {
		t.Fatalf("live result = %+v", res)
	}
	// Invalid actions land in rejected/ with the reason.
	put(t, w.Dir, "003.json", []byte(`{"id":"003","action":"whisper","to":"Nobody","text":"hi"}`))
	if res := waitFor(t, filepath.Join(w.Dir, inbox.RejectedDir, "003.json")); res.Status != "rejected" || res.Reason == "" {
		t.Fatalf("rejected result = %+v", res)
	}
	put(t, w.Dir, "004.json", []byte(`not json`))
	if res := waitFor(t, filepath.Join(w.Dir, inbox.RejectedDir, "004.json")); res.Status != "rejected" {
		t.Fatalf("malformed result = %+v", res)
	}
	// The same action id again is applied once.
	put(t, w.Dir, "005.json", say("002", "And now live."))
	if res := waitFor(t, filepath.Join(w.Dir, inbox.DoneDir, "005.json")); res.Status != "duplicate" {
		t.Fatalf("repeat result = %+v", res)
	}
	got := messages(t, h)
	if len(got) != 2 {
		t.Fatalf("messages = %v, want 2", got)
	}
	for _, n := range []string{"001.json", "002.json", "003.json", "004.json", "005.json"} {
		if _, err := os.Stat(filepath.Join(w.Dir, n)); !os.IsNotExist(err) {
			t.Fatalf("%s is still in the inbox", n)
		}
	}
}

func TestCrashBetweenResultAndRemoveAppliesOnce(t *testing.T) {
	dir := t.TempDir()
	h := hub(t, dir)
	w := inbox.New(h, "Anna Berger")
	for _, d := range []string{w.Dir, filepath.Join(w.Dir, inbox.DoneDir), filepath.Join(w.Dir, inbox.RejectedDir)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, w.Dir, "001.json", say("001", "only once"))
	w.Process(context.Background(), filepath.Join(w.Dir, "001.json"))
	// Simulate the crash: the action file is back, the result exists.
	put(t, w.Dir, "001.json", say("001", "only once"))
	w.Scan(context.Background())
	if _, err := os.Stat(filepath.Join(w.Dir, "001.json")); !os.IsNotExist(err) {
		t.Fatal("the leftover action file was not removed")
	}
	if got := messages(t, h); len(got) != 1 {
		t.Fatalf("messages = %v, want exactly 1", got)
	}
}

func TestTemporaryFilesAreIgnored(t *testing.T) {
	dir := t.TempDir()
	h := hub(t, dir)
	w := inbox.New(h, "Anna Berger")
	if err := os.MkdirAll(w.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Dir, ".half.json.tmp"), []byte(`{"id":`), 0o644); err != nil {
		t.Fatal(err)
	}
	w.Scan(context.Background())
	if _, err := os.Stat(filepath.Join(w.Dir, ".half.json.tmp")); err != nil {
		t.Fatal("a temporary file was touched")
	}
	if got := messages(t, h); len(got) != 0 {
		t.Fatalf("messages = %v", got)
	}
}
