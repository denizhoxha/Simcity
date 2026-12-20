package types

// Origin labels (design v2 M3, owner decision 5) mark how a prompt item
// was produced, not which stream it came from:
//
//	witnessed — a raw event the agent was authorized to see. It records
//	            that something was said, not that it is true.
//	ratified  — the current value in the state stream (R3.11); only
//	            change_state alters shared state.
//	inferred  — model-produced (M2 consolidation summaries, M4 carryover
//	            lessons). "Your own notes (may be wrong)".
type Origin string

const (
	OriginWitnessed Origin = "witnessed"
	OriginRatified  Origin = "ratified"
	OriginInferred  Origin = "inferred"
)

// KnownOrigin reports whether o is a recognized origin label.
func KnownOrigin(o Origin) bool {
	switch o {
	case OriginWitnessed, OriginRatified, OriginInferred:
		return true
	}
	return false
}
