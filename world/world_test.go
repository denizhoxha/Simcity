package world_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

func bootstrap(t *testing.T, agents ...string) (*world.Hub, string) {
	t.Helper()
	dir := t.TempDir()
	q := queue.New()
	opts := world.BootstrapOptions{
		DataDir:        dir,
		Topic:          "test topic",
		Agents:         agents,
		ConflictPolicy: world.PolicyLWW,
		PromptVersion:  "test-v1",
	}
	hub, created, err := world.BootstrapSession(context.Background(), opts, q)
	if err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	if !created {
		t.Fatal("expected a created session")
	}
	return hub, dir
}

func bootstrapResume(t *testing.T, dir string) (*world.Hub, error) {
	t.Helper()
	q := queue.New()
	opts := world.BootstrapOptions{DataDir: dir, SessionID: sessionIDOf(t, dir)}
	hub, _, err := world.BootstrapSession(context.Background(), opts, q)
	return hub, err
}

func sessionIDOf(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			return e.Name()
		}
	}
	t.Fatal("no session dir found")
	return ""
}

func appendMessage(t *testing.T, hub *world.Hub, actor, text string) types.Event {
	t.Helper()
	payload, _ := json.Marshal(types.MessagePayload{Text: text})
	ev, err := hub.Append(context.Background(), types.Event{
		StreamID:  types.StreamPublic,
		EventType: types.EventMessage,
		Actor:     actor,
		Payload:   payload,
	})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	return ev
}

func readPublic(t *testing.T, hub *world.Hub) []types.Event {
	t.Helper()
	evs, err := hub.Observer().AllPublicEvents(context.Background())
	if err != nil {
		t.Fatalf("AllPublicEvents: %v", err)
	}
	return evs
}

// T1: basic event delivery — a relevant agent wakes after an event.
func TestT1BasicEventDelivery(t *testing.T) {
	ctx := context.Background()
	hub, _ := bootstrap(t, "Ada", "Bo", "Cy")

	ev := appendMessage(t, hub, "Ada", "hello world")
	if ev.StreamSeq != 1 {
		t.Fatalf("seq = %d, want 1", ev.StreamSeq)
	}

	// Public events wake every agent (in-process push at commit, R3.5/D1).
	for _, a := range []string{"Ada", "Bo", "Cy"} {
		if hub.Queue().Depth(a) != 1 {
			t.Fatalf("agent %s: wake depth = %d, want 1", a, hub.Queue().Depth(a))
		}
	}

	// The woken agent reads the durable event after its cursor.
	res, err := hub.ReadUnread(ctx, "Bo")
	if err != nil {
		t.Fatalf("ReadUnread: %v", err)
	}
	batch := res.Batches[types.StreamPublic]
	if len(batch) != 1 || batch[0].EventID != ev.EventID {
		t.Fatalf("Bo batch = %+v", batch)
	}
	if res.Cursors[types.StreamPublic] != -1 {
		t.Fatalf("cursor = %d, want -1 (fresh)", res.Cursors[types.StreamPublic])
	}
}

// T2: duplicate wake-up signals — no duplicate action application.
func TestT2DuplicateWakeIdempotency(t *testing.T) {
	ctx := context.Background()
	hub, _ := bootstrap(t, "Ada", "Bo")

	// Duplicate wake signals coalesce and are harmless.
	appendMessage(t, hub, "Ada", "one")
	appendMessage(t, hub, "Ada", "two")
	if hub.Queue().Depth("Bo") != 1 {
		t.Fatalf("duplicate wakes did not coalesce: depth = %d", hub.Queue().Depth("Bo"))
	}

	// Applying the same decision twice is a no-op the second time (R3.6).
	d := types.Decision{
		DecisionID: types.NewDecisionID(),
		ActionID:   types.NewActionID(),
		SessionID:  hub.SessionID(),
		AgentID:    "Ada",
		Action:     types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "idem"},
		Stage:      types.StageDecisionPersisted,
	}
	if err := hub.PersistDecision(ctx, &d); err != nil {
		t.Fatalf("PersistDecision: %v", err)
	}
	out1, err := hub.ApplyDecision(ctx, d)
	if err != nil {
		t.Fatalf("ApplyDecision 1: %v", err)
	}
	if out1.Duplicate || len(out1.Events) != 1 {
		t.Fatalf("first apply = %+v", out1)
	}
	out2, err := hub.ApplyDecision(ctx, d)
	if err != nil {
		t.Fatalf("ApplyDecision 2: %v", err)
	}
	if !out2.Duplicate || len(out2.Events) != 0 {
		t.Fatalf("second apply must be a duplicate no-op: %+v", out2)
	}
	// 2 test-appended messages + 1 applied decision; the duplicate apply
	// must not add anything.
	if n := len(readPublic(t, hub)); n != 3 {
		t.Fatalf("public events = %d, want 3 (no duplicate application)", n)
	}
}

// T3: out-of-order wake-up signals — correct logical processing order.
// Logical order comes from stream_seq, never from wake/listing order (R3.7).
func TestT3OutOfOrderWakeSignals(t *testing.T) {
	ctx := context.Background()
	hub, _ := bootstrap(t, "Ada", "Bo")

	var ids []string
	for i := 1; i <= 5; i++ {
		ev := appendMessage(t, hub, "Ada", fmt.Sprintf("msg-%d", i))
		ids = append(ids, ev.EventID)
	}
	// Simulate wake signals arriving in a scrambled order.
	hub.Queue().Mark(queue.WakeSignal{AgentID: "Bo", Reason: queue.ReasonEvent})
	hub.Queue().Mark(queue.WakeSignal{AgentID: "Bo", Reason: queue.ReasonEvent})

	res, err := hub.ReadUnread(ctx, "Bo")
	if err != nil {
		t.Fatalf("ReadUnread: %v", err)
	}
	batch := res.Batches[types.StreamPublic]
	if len(batch) != 5 {
		t.Fatalf("batch = %d events, want 5", len(batch))
	}
	for i, ev := range batch {
		if ev.StreamSeq != int64(i+1) {
			t.Fatalf("position %d: seq %d — logical order violated", i, ev.StreamSeq)
		}
		if ev.EventID != ids[i] {
			t.Fatalf("position %d: wrong event identity", i)
		}
	}
}

// T4: message burst/coalescing — no actual message/event content lost.
func TestT4BurstCoalescingNoContentLoss(t *testing.T) {
	ctx := context.Background()
	hub, _ := bootstrap(t, "Ada", "Bo", "Cy")

	const n = 50
	want := make([]string, 0, n)
	for i := 0; i < n; i++ {
		text := fmt.Sprintf("burst-message-%03d", i)
		want = append(want, text)
		appendMessage(t, hub, "Ada", text)
	}
	// The wake queue coalesces (R3.5/D5) ...
	if d := hub.Queue().Depth("Bo"); d > 1 {
		t.Fatalf("queue depth = %d, want at most 1 (coalesced)", d)
	}
	// ... but every durable event is readable after the cursor, intact.
	res, err := hub.ReadUnread(ctx, "Bo")
	if err != nil {
		t.Fatalf("ReadUnread: %v", err)
	}
	batch := res.Batches[types.StreamPublic]
	if len(batch) != n {
		t.Fatalf("durable events = %d, want %d (content lost)", len(batch), n)
	}
	for i, ev := range batch {
		pl, err := types.DecodeMessage(ev.Payload)
		if err != nil {
			t.Fatalf("decode %d: %v", i, err)
		}
		if pl.Text != want[i] {
			t.Fatalf("event %d: text %q, want %q", i, pl.Text, want[i])
		}
	}
}

// T5: runner crash — agent resumes from durable progress.
func TestT5CrashRecoveryFromPersistedLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := ""
	{
		hub, d := bootstrap(t, "Ada", "Bo")
		dir = d

		// Ada reads events and persists the decision, but crashes before
		// applying it (T5: crash after DECISION_PERSISTED).
		appendMessage(t, hub, "Bo", "pre-crash context")
		res, err := hub.ReadUnread(ctx, "Ada")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Batches[types.StreamPublic]) != 1 {
			t.Fatalf("batch = %d, want 1", len(res.Batches[types.StreamPublic]))
		}
		ranges := []types.CursorRange{{Stream: types.StreamPublic, From: -1, To: 1}}
		if err := hub.SavePendingRead(ctx, "Ada", ranges); err != nil {
			t.Fatal(err)
		}
		d1 := types.Decision{
			DecisionID:   types.NewDecisionID(),
			ActionID:     types.NewActionID(),
			SessionID:    hub.SessionID(),
			AgentID:      "Ada",
			Action:       types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "resumed"},
			CursorRanges: ranges,
			Stage:        types.StageDecisionPersisted,
			CreatedAt:    time.Now().UTC(),
		}
		if err := hub.PersistDecision(ctx, &d1); err != nil {
			t.Fatal(err)
		}
		d1.Stage = types.StageDecisionPersisted
		if err := hub.PersistDecision(ctx, &d1); err != nil {
			t.Fatal(err)
		}
		if err := hub.SetPendingDecision(ctx, "Ada", &d1); err != nil {
			t.Fatal(err)
		}
	}

	// Restart: new hub over the same data dir (new queue = lost wakes).
	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	works, err := hub2.RecoverPending(ctx)
	if err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	if len(works) != 1 || works[0].AgentID != "Ada" || works[0].Decision == nil {
		t.Fatalf("RecoverPending = %+v, want Ada's persisted decision", works)
	}
	if works[0].Decision.Stage != types.StageDecisionPersisted {
		t.Fatalf("recovered stage = %s", works[0].Decision.Stage)
	}

	// Resume: apply the persisted decision (idempotent), advance cursor.
	if _, err := hub2.ApplyDecision(ctx, *works[0].Decision); err != nil {
		t.Fatalf("resume apply: %v", err)
	}
	if err := hub2.AdvanceCursor(ctx, "Ada", works[0].Decision.CursorRanges); err != nil {
		t.Fatalf("resume advance: %v", err)
	}
	// 1 pre-crash context message + 1 resumed decision message.
	if n := len(readPublic(t, hub2)); n != 2 {
		t.Fatalf("public events after recovery = %d, want exactly 2", n)
	}
	// Reconciliation re-enqueues wakes for anything unread (R3.12).
	if err := hub2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if hub2.Queue().Depth("Bo") != 1 {
		t.Fatalf("Bo reconcile depth = %d, want 1", hub2.Queue().Depth("Bo"))
	}
	// Reconciliation is idempotent.
	if err := hub2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if hub2.Queue().Depth("Bo") != 1 {
		t.Fatal("reconciliation is not idempotent")
	}
}

// T5b: crash before a decision existed — EVENTS_READ pending is recovered
// by re-reading (the interrupted LLM request may be repeated, R4.3).
func TestT5bCrashBeforeDecision(t *testing.T) {
	ctx := context.Background()
	hub, dir := bootstrap(t, "Ada", "Bo")
	appendMessage(t, hub, "Bo", "context")
	ranges := []types.CursorRange{{Stream: types.StreamPublic, From: -1, To: 1}}
	if err := hub.SavePendingRead(ctx, "Ada", ranges); err != nil {
		t.Fatal(err)
	}

	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	works, err := hub2.RecoverPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(works) != 1 || works[0].Decision != nil {
		t.Fatalf("RecoverPending = %+v, want EVENTS_READ-only pending", works)
	}
}

// T6: crash after action application — the action is not applied twice.
func TestT6CrashAfterApplyNoDoubleApplication(t *testing.T) {
	ctx := context.Background()
	hub, dir := bootstrap(t, "Ada", "Bo")

	d := types.Decision{
		DecisionID:   types.NewDecisionID(),
		ActionID:     types.NewActionID(),
		SessionID:    hub.SessionID(),
		AgentID:      "Ada",
		Action:       types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "once only"},
		CursorRanges: []types.CursorRange{{Stream: types.StreamPublic, From: -1, To: 0}},
		Stage:        types.StageDecisionPersisted,
		CreatedAt:    time.Now().UTC(),
	}
	if err := hub.PersistDecision(ctx, &d); err != nil {
		t.Fatal(err)
	}
	// The real cycle persists the pending decision in the checkpoint before
	// applying (R3.6); simulate the same durable sequence.
	if err := hub.SavePendingRead(ctx, "Ada", d.CursorRanges); err != nil {
		t.Fatal(err)
	}
	if err := hub.SetPendingDecision(ctx, "Ada", &d); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	// Crash here: ACTION_APPLIED persisted, cursor NOT advanced.

	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	works, err := hub2.RecoverPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(works) != 1 || works[0].Decision == nil ||
		!works[0].Decision.Stage.AtLeast(types.StageActionApplied) {
		t.Fatalf("RecoverPending = %+v, want applied-but-unadvanced decision", works)
	}
	// Recovery must NOT re-apply: the applied set is rebuilt from durable
	// decision records, and event IDs are deterministic per action.
	out, err := hub2.ApplyDecision(ctx, *works[0].Decision)
	if err != nil {
		t.Fatalf("resume apply: %v", err)
	}
	if !out.Duplicate {
		t.Fatal("recovery re-applied an already-applied action (T6 violation)")
	}
	if err := hub2.AdvanceCursor(ctx, "Ada", works[0].Decision.CursorRanges); err != nil {
		t.Fatal(err)
	}
	if n := len(readPublic(t, hub2)); n != 1 {
		t.Fatalf("public events = %d, want 1 (action applied exactly once)", n)
	}
}

// T7: concurrent state changes — no silent lost updates (R3.11).
func TestT7ConcurrentStateChanges(t *testing.T) {
	ctx := context.Background()
	hub, _ := bootstrap(t, "A1", "A2", "A3", "A4", "A5", "A6")

	// A trigger event all decisions are decided against.
	trigger := appendMessage(t, hub, "A1", "go")
	triggerIDs := []string{trigger.EventID}

	const writers = 6
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 1; i <= writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			value, _ := json.Marshal(map[string]any{"writer": fmt.Sprintf("A%d", i), "n": i})
			_, err := hub.ApplyChangeState(ctx, fmt.Sprintf("A%d", i), "position", value, triggerIDs, types.NewActionID())
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ApplyChangeState: %v", err)
	}

	// No silent lost updates: every write is a durable event.
	stateEvents, err := hub.Observer().AllStateEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stateEvents) != writers {
		t.Fatalf("state events = %d, want %d (lost updates)", len(stateEvents), writers)
	}
	// The snapshot reflects the last committed write.
	snap := hub.StateSnapshot()
	v, ok := snap["position"]
	if !ok {
		t.Fatal("key 'position' missing from snapshot")
	}
	if v.Seq != stateEvents[len(stateEvents)-1].StreamSeq {
		t.Fatalf("snapshot seq %d != last event seq %d", v.Seq, stateEvents[len(stateEvents)-1].StreamSeq)
	}
	// Conflicts are recorded explicitly (LWW policy): writers deciding
	// against the old trigger batch see the conflict flag.
	conflicts := 0
	for _, ev := range stateEvents {
		pl, err := types.DecodeStateChange(ev.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if pl.Conflict {
			conflicts++
			if pl.SupersededSeq <= 0 {
				t.Fatal("conflict event without superseded_seq")
			}
		}
	}
	if conflicts != writers-1 {
		t.Fatalf("conflict-flagged events = %d, want %d", conflicts, writers-1)
	}
}

// T7b: reject policy — conflicting writes are rejected, not silently applied.
func TestT7bRejectPolicy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	q := queue.New()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir:        dir,
		Topic:          "reject test",
		Agents:         []string{"A1", "A2"},
		ConflictPolicy: world.PolicyReject,
	}, q)
	if err != nil {
		t.Fatal(err)
	}
	trigger := appendMessage(t, hub, "A1", "go")
	triggerIDs := []string{trigger.EventID}

	val1, _ := json.Marshal("first")
	if _, err := hub.ApplyChangeState(ctx, "A1", "decision", val1, triggerIDs, types.NewActionID()); err != nil {
		t.Fatalf("first write: %v", err)
	}
	val2, _ := json.Marshal("second")
	_, err = hub.ApplyChangeState(ctx, "A2", "decision", val2, triggerIDs, types.NewActionID())
	if !errors.Is(err, world.ErrStateConflict) {
		t.Fatalf("second write err = %v, want ErrStateConflict (reject policy)", err)
	}
	stateEvents, _ := hub.Observer().AllStateEvents(ctx)
	if len(stateEvents) != 1 {
		t.Fatalf("state events = %d, want 1 (rejected write not committed)", len(stateEvents))
	}
}

// State subscriptions (R3.9): only interested agents are woken.
func TestStateSubscriptions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	q := queue.New()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir:       dir,
		Topic:         "subs",
		Agents:        []string{"Bo", "Cy"},
		Subscriptions: map[string][]string{"Bo": {"position"}, "Cy": {"budget"}},
	}, q)
	if err != nil {
		t.Fatal(err)
	}
	val, _ := json.Marshal(42)
	if _, err := hub.ApplyChangeState(ctx, "Bo", "position", val, nil, ""); err != nil {
		t.Fatal(err)
	}
	if hub.Queue().Depth("Bo") != 1 {
		t.Fatal("subscriber Bo not woken for its key")
	}
	if hub.Queue().Depth("Cy") != 0 {
		t.Fatal("Cy woken for an uninteresting key")
	}
}

// T15: export reconstruction — the human-readable transcript matches the
// stored events (R3.2, R3.7, R5.1).
func TestT15TranscriptReconstruction(t *testing.T) {
	ctx := context.Background()
	hub, dir := bootstrap(t, "Ada", "Bo")

	appendMessage(t, hub, "Ada", "first thought")
	appendMessage(t, hub, "Bo", "reply: first thought")
	if _, _, err := hub.InjectIntervention(ctx, "operator", "int-1", "stay on topic", nil); err != nil {
		t.Fatal(err)
	}
	val, _ := json.Marshal("patch-first")
	if _, err := hub.ApplyChangeState(ctx, "Bo", "decision", val, nil, ""); err != nil {
		t.Fatal(err)
	}

	if err := hub.Observer().RebuildProjections(ctx); err != nil {
		t.Fatalf("RebuildProjections: %v", err)
	}

	// Transcript file matches a fresh reconstruction from durable events.
	public := readPublic(t, hub)
	want := world.BuildTranscript(public)
	data, err := os.ReadFile(filepath.Join(dir, sessionIDOf(t, dir), "projections", "public", "conversation.md"))
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if string(data) != want {
		t.Fatalf("transcript mismatch:\n--- stored ---\n%s\n--- rebuilt ---\n%s", data, want)
	}
	// Every public message text appears, in stream_seq order.
	lines := 0
	for _, ev := range public {
		if ev.EventType == types.EventMessage {
			pl, _ := types.DecodeMessage(ev.Payload)
			if !containsStr(string(data), pl.Text) {
				t.Fatalf("message %q missing from transcript", pl.Text)
			}
			lines++
		}
	}
	if lines != 2 {
		t.Fatalf("transcript message lines = %d, want 2", lines)
	}

	// State snapshot projection matches the state stream.
	snapData, err := os.ReadFile(filepath.Join(dir, sessionIDOf(t, dir), "projections", "state", "state.json"))
	if err != nil {
		t.Fatalf("read state projection: %v", err)
	}
	var snap map[string]world.StateView
	if err := json.Unmarshal(snapData, &snap); err != nil {
		t.Fatal(err)
	}
	if string(snap["decision"].Value) != `"patch-first"` {
		t.Fatalf("state projection = %s", snapData)
	}
}

// Intervention idempotency and audit (R4.5).
func TestInterventionIdempotent(t *testing.T) {
	ctx := context.Background()
	hub, _ := bootstrap(t, "Ada", "Bo")

	ev1, existing1, err := hub.InjectIntervention(ctx, "operator", "int-42", "pause and reflect", nil)
	if err != nil || existing1 {
		t.Fatalf("inject 1: %v %v", err, existing1)
	}
	ev2, existing2, err := hub.InjectIntervention(ctx, "operator", "int-42", "pause and reflect", nil)
	if err != nil {
		t.Fatalf("inject 2: %v", err)
	}
	if !existing2 || ev1.EventID != ev2.EventID {
		t.Fatalf("re-injection not idempotent: %v %v", ev1.EventID, ev2.EventID)
	}
	events, _ := hub.Observer().AllInterventionEvents(ctx)
	if len(events) != 1 {
		t.Fatalf("intervention events = %d, want 1", len(events))
	}
	// Agents are woken by interventions but privacy rules still hold.
	if hub.Queue().Depth("Ada") != 1 || hub.Queue().Depth("Bo") != 1 {
		t.Fatal("intervention did not wake agents")
	}
	// Schema validation: source and id are required.
	if _, _, err := hub.InjectIntervention(ctx, "", "x", "y", nil); err == nil {
		t.Fatal("intervention without source accepted")
	}
	if _, _, err := hub.InjectIntervention(ctx, "op", "", "y", nil); err == nil {
		t.Fatal("intervention without id accepted")
	}
}

// Session and agent lifecycle transitions are durable events (R2.8, R2.9).
func TestLifecycleTransitions(t *testing.T) {
	ctx := context.Background()
	hub, _ := bootstrap(t, "Ada", "Bo")

	if err := hub.TransitionSession(ctx, types.SessionPaused, "operator pause"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := hub.TransitionSession(ctx, types.SessionRunning, "resume"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := hub.TransitionAgent(ctx, "Ada", types.AgentWaiting, "wait"); err != nil {
		t.Fatalf("ada waiting: %v", err)
	}
	if err := hub.TransitionAgent(ctx, "Ada", types.AgentStopped, "done"); err != nil {
		t.Fatalf("ada stopped: %v", err)
	}
	// Terminal states reject further transitions (R2.9).
	if err := hub.TransitionAgent(ctx, "Ada", types.AgentActive, "x"); err == nil {
		t.Fatal("terminal agent transitioned")
	}
	// Invalid session transition rejected (R2.8: COMPLETED is terminal).
	if err := hub.TransitionSession(ctx, types.SessionCompleted, "end"); err != nil {
		t.Fatal(err)
	}
	if err := hub.TransitionSession(ctx, types.SessionPaused, "x"); err == nil {
		t.Fatal("completed session transitioned")
	}

	// Transitions are recorded as durable events.
	events, _ := hub.Observer().AllInterventionEvents(ctx)
	lifecycle := 0
	for _, ev := range events {
		if ev.EventType != types.EventLifecycle {
			continue
		}
		lifecycle++
		pl, err := types.DecodeLifecycle(ev.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if pl.From == "" || pl.To == "" {
			t.Fatalf("lifecycle event missing from/to: %+v", pl)
		}
	}
	if lifecycle != 5 {
		t.Fatalf("lifecycle events = %d, want 5", lifecycle)
	}
}

// Wake-up latency is measured separately from LLM latency (R5.6) and the
// P95 target (< 2s) is trivially met in-process — but still measured.
func TestWakeLatencyMeasured(t *testing.T) {
	hub, _ := bootstrap(t, "Ada", "Bo")
	for i := 0; i < 100; i++ {
		appendMessage(t, hub, "Ada", fmt.Sprintf("latency-%d", i))
		hub.BeginCycle("Bo")
	}
	snap := hub.Metrics().Snapshot()
	if snap.WakeLatencyP95Ms <= 0 {
		t.Fatal("wake latency not measured")
	}
	if snap.WakeLatencyP95Ms >= 2000 {
		t.Fatalf("wake latency P95 = %fms, target < 2000ms (R3.5)", snap.WakeLatencyP95Ms)
	}
	t.Logf("event-to-wake latency: P50=%.3fms P95=%.3fms (target < 2000ms)",
		snap.WakeLatencyP50Ms, snap.WakeLatencyP95Ms)
}

// Hub-level private isolation (M3 core; full agent-level tests in agents/).
func TestPrivateIsolationAtHub(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	q := queue.New()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir:        dir,
		Topic:          "private test",
		Agents:         []string{"Ada", "Bo", "Cy"},
		PrivateChannel: true,
	}, q)
	if err != nil {
		t.Fatal(err)
	}

	// Validation: note to self / unknown recipient / disabled channel.
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Ada", Text: "x"}); err == nil {
		t.Fatal("note-to-self accepted")
	}
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Dave", Text: "x"}); err == nil {
		t.Fatal("note-to-unknown accepted")
	}
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "ok"}); err != nil {
		t.Fatalf("valid say rejected: %v", err)
	}

	// Apply a note decision: private event + public stub only.
	d := types.Decision{
		DecisionID: types.NewDecisionID(),
		ActionID:   types.NewActionID(),
		SessionID:  hub.SessionID(),
		AgentID:    "Ada",
		Action:     types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "whisper-text-742"},
		Stage:      types.StageDecisionPersisted,
	}
	out, err := hub.ApplyDecision(ctx, d)
	if err != nil {
		t.Fatalf("apply note: %v", err)
	}
	if len(out.Events) != 3 {
		t.Fatalf("note applied %d events, want 3 (private + stub + sender copy)", len(out.Events))
	}

	// Recipient reads it; others cannot.
	boRes, err := hub.ReadUnread(ctx, "Bo")
	if err != nil {
		t.Fatal(err)
	}
	privStream := types.PrivateStream("Bo")
	if len(boRes.Batches[privStream]) != 1 {
		t.Fatal("recipient did not receive the private event")
	}
	cyRes, err := hub.ReadUnread(ctx, "Cy")
	if err != nil {
		t.Fatal(err)
	}
	if len(cyRes.Batches[privStream]) != 0 {
		t.Fatal("Cy received another agent's private event (T8 violation)")
	}
	if _, err := hub.ReadUnread(ctx, "Ada"); err != nil {
		t.Fatal(err)
	}
	adaRes, _ := hub.ReadUnread(ctx, "Ada")
	if len(adaRes.Batches[privStream]) != 0 {
		t.Fatal("sender's ReadUnread leaked the private stream")
	}
	if _, err := hub.ListEventsAfter(ctx, "Cy", privStream, 0, 0); err == nil {
		t.Fatal("Cy authorized to list Bo's private stream")
	}

	// Public log carries the stub only (R5.2).
	public := readPublic(t, hub)
	if len(public) != 1 || public[0].EventType != types.EventPrivateNoteStub {
		t.Fatalf("public stream = %+v, want only the stub", public)
	}
	stubPL, _ := types.DecodeNoteStub(public[0].Payload)
	if stubPL.To != "Bo" || !containsStr(stubPL.Stub, "Bo") {
		t.Fatalf("stub payload = %+v", stubPL)
	}
	if containsStr(string(public[0].Payload), "whisper-text-742") {
		t.Fatal("whisper text leaked into the public stub")
	}

	// Observer-only private index (R3.8).
	index := hub.Observer().PrivateIndex()
	if len(index) != 1 || index[0].Text != "whisper-text-742" || index[0].From != "Ada" || index[0].To != "Bo" {
		t.Fatalf("private index = %+v", index)
	}

	// Private disabled session rejects note.
	dir2 := t.TempDir()
	hub2, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir2, Topic: "no private", Agents: []string{"Ada", "Bo"},
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := hub2.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "x"}); err == nil {
		t.Fatal("note accepted with private channel disabled")
	}
}

// Whisper network graph export (R5.4, M3).
func TestWhisperGraphExport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "graph", Agents: []string{"Ada", "Bo", "Cy"}, PrivateChannel: true,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		d := types.Decision{
			DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
			SessionID: hub.SessionID(), AgentID: "Ada",
			Action: types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: fmt.Sprintf("w%d", i)},
			Stage:  types.StageDecisionPersisted,
		}
		if _, err := hub.ApplyDecision(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	d := types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Cy",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "w-cy"},
		Stage:  types.StageDecisionPersisted,
	}
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}

	g, err := hub.Observer().ExportWhisperGraph(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if g.Edges["Ada->Bo"] != 3 || g.Edges["Cy->Bo"] != 1 {
		t.Fatalf("edges = %+v", g.Edges)
	}
	if len(g.Hubs) == 0 || g.Hubs[0] != "Bo" {
		t.Fatalf("hubs = %+v, want Bo first", g.Hubs)
	}
	if g.Total != 4 {
		t.Fatalf("total = %d", g.Total)
	}
	// Exported as an artifact.
	if _, err := os.Stat(filepath.Join(dir, sessionIDOf(t, dir), "artifacts", "whisper_graph.json")); err != nil {
		t.Fatalf("whisper graph artifact missing: %v", err)
	}
}

func containsStr(s, sub string) bool {
	return strings.Contains(s, sub)
}
