package agents_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"corridor/llm"
	"corridor/types"
)

func changeStateAction(key string, value any) string {
	v, _ := json.Marshal(value)
	b, _ := json.Marshal(types.Action{SchemaVersion: 1, Action: types.ActionChangeState, Key: key, Value: v})
	return string(b)
}

// M3 (design v2): every prompt item is labelled by how it was produced —
// witnessed (raw authorized event; a privately received whisper is
// witnessed), ratified (current state-stream value), inferred (none until
// M2). The system prompt says once that witnessed means "said", not
// "true".
func TestOriginLabelsInPrompts(t *testing.T) {
	dir := t.TempDir()
	const secret = "origin-secret-7"
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: sayAction("hello corridor")},
		llm.ScriptedResponse{Content: changeStateAction("phase", "pilot")},
		llm.ScriptedResponse{Content: whisperAction("Bo", secret)},
		llm.ScriptedResponse{Content: waitAction(0)},
		llm.ScriptedResponse{Content: stopAction()},
	)
	bo := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "(no private messages yet)", Content: waitAction(0)},
		llm.ScriptedResponse{MatchOn: "bo ack", Content: waitAction(60000)},
		llm.ScriptedResponse{MatchOn: secret, Content: sayAction("bo ack")},
	)
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo},
		private:  true,
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// System prompt: the witnessed caveat, stated once.
	sysCaveats := 0
	for _, call := range ada.Calls() {
		if strings.Contains(call.System, "that something was said, NOT that it is true") {
			sysCaveats++
		}
	}
	if sysCaveats == 0 {
		t.Fatal("system prompt lacks the witnessed = said-not-true caveat")
	}
	if !strings.Contains(ada.Calls()[0].System, "[ratified]") || !strings.Contains(ada.Calls()[0].System, "[inferred]") {
		t.Fatal("system prompt does not explain all three origin labels")
	}

	// Sender's later prompts: public message witnessed, sent whisper
	// witnessed, state value ratified.
	sawState, sawSentWitnessed, sawPubWitnessed := false, false, false
	for _, call := range ada.Calls() {
		if strings.Contains(call.User, "[ratified] phase =") {
			sawState = true
		}
		if strings.Contains(call.User, "[witnessed]") && strings.Contains(call.User, "You whispered to Bo: "+secret) {
			sawSentWitnessed = true
		}
		if strings.Contains(call.User, "[witnessed]") && strings.Contains(call.User, "hello corridor") {
			sawPubWitnessed = true
		}
	}
	if !sawState {
		t.Fatal("state value never rendered as [ratified]")
	}
	if !sawSentWitnessed {
		t.Fatal("sent whisper never rendered as [witnessed]")
	}
	if !sawPubWitnessed {
		t.Fatal("public message never rendered as [witnessed]")
	}

	// Recipient: the received whisper is witnessed.
	recvWitnessed := false
	for _, call := range bo.Calls() {
		if strings.Contains(call.User, "[witnessed]") && strings.Contains(call.User, "Ada whispered to you: "+secret) {
			recvWitnessed = true
		}
	}
	if !recvWitnessed {
		t.Fatal("received whisper never rendered as [witnessed]")
	}
}
