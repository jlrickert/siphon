// Package engine holds the contracts the rest of siphon is built against:
// what a connection resolves to (Target), a live way to reach it (Link) and
// who makes one (Connector), what an engine provides (Engine, Session,
// Planner), what a move is made of (Spec, DumpPlan, Step, Loader), and what
// running one reports (Event).
//
// It imports nothing of siphon's and does no I/O. Engines live in
// engine/<name>; the library passes them to siphon.New, so there is no
// registry.
package engine
