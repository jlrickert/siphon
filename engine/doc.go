// Package engine holds the contracts the rest of siphon is built against:
// what a connection resolves to (Target), a live way to reach it (Link) and
// who makes one (Connector), what an engine provides (Engine, Session,
// Planner), what a move is made of (Spec, DumpPlan, Step, Loader), and what
// running one reports (Event).
//
// Things to keep true:
//
//   - It imports nothing of siphon's, does no I/O and holds no behaviour
//     beyond reading its own values. What engines share is in
//     internal/enginekit. Engines live in engine/<name> and are passed to
//     siphon.New; there is no registry.
//   - A Target is plain data: no functions, connections or open files. A Link
//     is what is live.
//   - A password is used only by the Connector that logs in. Password prints
//     as [password] whatever the format.
//   - A Planner is pure. What it needs to know about the source beyond the
//     inventory, its session gathers as Facts first.
//   - Capabilities are declared once, in Caps, and requests are checked
//     against them before anything is connected to.
//   - Only an engine reads its own Facts.
package engine
