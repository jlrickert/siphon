package agent

import "github.com/jlrickert/siphon/secret"

// Decision is what an entry's policy makes of a request.
type Decision int

const (
	// Ask: a person must say yes.
	Ask Decision = iota
	// Allow: the entry needs no yes.
	Allow
	// Remembered: the entry asks once per unlock, and was approved since
	// the agent was last unlocked.
	Remembered
)

func (d Decision) String() string {
	switch d {
	case Allow:
		return "allow"
	case Remembered:
		return "remembered"
	}
	return "ask"
}

// Decide is the policy, and nothing else: whether a request for e needs a
// person's yes. remembered says whether a yes for e was given since the
// agent was last unlocked. It is pure, so what it decides is exactly what
// the vault says: a policy it does not know asks.
//
// Whether the request may use e at all (its binding) is checked before.
func Decide(e secret.Entry, remembered bool) Decision {
	switch e.Policy {
	case secret.PolicyAllow:
		return Allow
	case secret.PolicyOnce:
		if remembered {
			return Remembered
		}
	}
	return Ask
}
