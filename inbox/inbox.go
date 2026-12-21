// Package inbox carries a human participant's actions into the session.
// The app writes each action as a JSON file into the human's inbox folder
// (<session>/inbox/<human>/); the watcher applies it through the world's
// SubmitHumanAction and moves it to done/ or rejected/ with the outcome.
//
// Writers must create the file under a name starting with "." (or ending
// in ".tmp") and rename it into place: only complete *.json files are
// read. Change notifications come from the operating system (fsnotify);
// a scan at start picks up files written while the engine was not
// running, and a slow fallback scan covers anything a notification
// missed. Applying is idempotent by the action id, so a file seen twice
// commits once.
//
// Dependency rule: inbox -> world, types.
package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"corridor/types"
	"corridor/world"
)

// Folder names inside a human's inbox.
const (
	DoneDir     = "done"
	RejectedDir = "rejected"
)

// FallbackScan is how often the watcher rescans the folder in case a
// change notification was missed.
const FallbackScan = 5 * time.Second

// Dir returns a human's inbox folder inside a session folder.
func Dir(sessionDir, human string) string {
	return filepath.Join(sessionDir, "inbox", human)
}

// Watcher applies one human's inbox.
type Watcher struct {
	Hub   *world.Hub
	Human string
	Dir   string
}

// New returns the watcher for a human seat of the hub's session.
func New(hub *world.Hub, human string) *Watcher {
	return &Watcher{Hub: hub, Human: human, Dir: Dir(hub.SessionDir(), human)}
}

// Run watches the inbox until ctx is done.
func (w *Watcher) Run(ctx context.Context) error {
	for _, d := range []string{w.Dir, filepath.Join(w.Dir, DoneDir), filepath.Join(w.Dir, RejectedDir)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer fsw.Close()
	if err := fsw.Add(w.Dir); err != nil {
		return err
	}
	// Scan after the watch is in place, so a file written in between is
	// seen by one or the other (and applied once either way).
	w.Scan(ctx)
	fallback := time.NewTicker(FallbackScan)
	defer fallback.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-fsw.Events:
			if !ok {
				return nil
			}
			if ev.Has(fsnotify.Create) || ev.Has(fsnotify.Write) {
				if isActionFile(ev.Name) {
					w.Process(ctx, ev.Name)
				}
			}
		case err, ok := <-fsw.Errors:
			if !ok {
				return nil
			}
			log.Printf("corridor: inbox %s: watch error: %v (rescanning)", w.Human, err)
			w.Scan(ctx)
		case <-fallback.C:
			w.Scan(ctx)
		}
	}
}

// Scan applies every action file waiting in the inbox, oldest name first.
func (w *Watcher) Scan(ctx context.Context) {
	entries, err := os.ReadDir(w.Dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && isActionFile(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		w.Process(ctx, filepath.Join(w.Dir, n))
	}
}

// isActionFile reports whether a file name is a complete action file:
// *.json, not hidden, not a temporary file.
func isActionFile(path string) bool {
	base := filepath.Base(path)
	return strings.HasSuffix(base, ".json") && !strings.HasPrefix(base, ".") && !strings.HasSuffix(base, ".tmp")
}

// Process applies one action file and moves it out of the inbox. A file
// that cannot be applied because of an I/O or storage error stays in
// place and is retried by the next scan.
func (w *Watcher) Process(ctx context.Context, path string) {
	base := filepath.Base(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return // already moved, or not readable yet
	}
	donePath := filepath.Join(w.Dir, DoneDir, base)
	if _, err := os.Stat(donePath); err == nil {
		// Applied before a crash that came between writing the result and
		// removing the action file.
		_ = os.Remove(path)
		return
	}
	res := types.HumanActionResult{ProcessedAt: time.Now().UTC()}
	ha, perr := types.ParseHumanAction(data)
	res.ID = ha.ID
	res.Action = ha.Action
	dest := donePath
	switch {
	case perr != nil:
		res.Status, res.Reason = "rejected", perr.Error()
		dest = filepath.Join(w.Dir, RejectedDir, base)
	default:
		out, serr := w.Hub.SubmitHumanAction(ctx, w.Human, ha)
		var verr *world.ValidationError
		switch {
		case serr == nil && out.Duplicate:
			res.Status = "duplicate"
		case serr == nil:
			res.Status = "applied"
			for _, ev := range out.Events {
				res.EventIDs = append(res.EventIDs, ev.EventID)
			}
		case errors.As(serr, &verr), errors.Is(serr, world.ErrStateConflict):
			res.Status, res.Reason = "rejected", serr.Error()
			dest = filepath.Join(w.Dir, RejectedDir, base)
		default:
			log.Printf("corridor: inbox %s: %s not applied yet: %v", w.Human, base, serr)
			return
		}
	}
	out, _ := json.MarshalIndent(res, "", "  ")
	tmp := filepath.Join(filepath.Dir(dest), "."+base+".tmp")
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		log.Printf("corridor: inbox %s: write result for %s: %v", w.Human, base, err)
		return
	}
	if err := os.Rename(tmp, dest); err != nil {
		log.Printf("corridor: inbox %s: store result for %s: %v", w.Human, base, err)
		return
	}
	_ = os.Remove(path)
	if res.Status == "rejected" {
		log.Printf("corridor: inbox %s: %s rejected: %s", w.Human, base, res.Reason)
	}
}
