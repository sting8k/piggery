package core_test

import (
	"strings"
	"testing"

	"github.com/sting8k/piggery/internal/core"
)

// The daemon's batch and ack rule for adapter events: a turn's mail is acked only by an ok turn_end
// with the turn's own key on the current run. A failed turn, another turn's key, and a turn left
// without an end (a new turn_start) ack nothing and do not wake; mail that arrives during a turn
// does not wake either, it is given at the next tool call or by blocking the end. The model's inbox
// during a turn reads into the turn.
func TestAdapterTurnAcksOnlyItsOwnEnd(t *testing.T) {
	var woken []string
	f := newFixture(t, nil, core.WithNotify(func(id string) { woken = append(woken, id) }),
		core.WithAbortPush(func(string) int { return 1 }))
	ev := func(a core.HarnessEventArgs) core.HarnessEventResult {
		t.Helper()
		r, err := f.e.HarnessEvent(ctx, f.bob, a)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	turn := func(id string) core.HarnessEventResult {
		return ev(core.HarnessEventArgs{Event: core.HarnessTurnStart, PromptID: id})
	}
	end := func(id, outcome string) core.HarnessEventResult {
		return ev(core.HarnessEventArgs{Event: core.HarnessTurnEnd, PromptID: id, Outcome: outcome})
	}
	pending := func() int {
		t.Helper()
		var n int
		f.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE to_id=? AND acked_at IS NULL`, f.bob.ParticipantID).Scan(&n)
		return n
	}

	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "one"})
	if r := turn("p1"); !strings.Contains(r.Text, "one") {
		t.Fatalf("turn_start text = %q; want the mail", r.Text)
	}
	if r := end("p1", core.HarnessOutcomeOK); r.Block || pending() != 0 {
		t.Fatalf("ok end = %+v, pending %d; want acked", r, pending())
	}

	// A failed turn acks nothing and does not wake; the mail comes again.
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "two"})
	woken = nil
	turn("p2")
	end("p2", core.HarnessOutcomeFailed)
	if pending() != 1 || len(woken) != 0 {
		t.Fatalf("after a failed turn: pending %d, woken %v", pending(), woken)
	}

	// Mail during a turn does not wake; the model's inbox and the next tool call give it.
	if r := turn("p3"); !strings.Contains(r.Text, "two") {
		t.Fatalf("turn p3 text = %q", r.Text)
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "three"})
	if len(woken) != 0 {
		t.Fatalf("woken during a turn: %v", woken)
	}
	if d := f.inbox(t, f.bob, nil); len(d) != 2 {
		t.Fatalf("inbox during the turn = %d messages", len(d))
	}
	if r := ev(core.HarnessEventArgs{Event: core.HarnessToolBoundary, PromptID: "p3"}); r.Text != "" {
		t.Fatalf("tool boundary gave mail the inbox already gave: %q", r.Text)
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "four"})
	if r := ev(core.HarnessEventArgs{Event: core.HarnessToolBoundary, PromptID: "p3"}); !strings.Contains(r.Text, "four") {
		t.Fatalf("tool boundary = %q; want the new mail", r.Text)
	}
	// Another turn's key ends nothing of this one's mail.
	end("other", core.HarnessOutcomeOK)
	if pending() != 3 {
		t.Fatalf("an end with another key acked: pending %d", pending())
	}

	// A turn with no end (Esc), then a new turn: the old one acks nothing. Mail arriving
	// before the end blocks it once, then the ok end acks everything the turn saw.
	turn("p4")
	turn("p5")
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "five"})
	if r := end("p5", core.HarnessOutcomeOK); !r.Block || !strings.Contains(r.Text, "five") {
		t.Fatalf("end with unseen mail = %+v; want a block with it", r)
	}
	woken = nil
	if r := end("p5", core.HarnessOutcomeOK); r.Block || pending() != 0 || len(woken) != 0 {
		t.Fatalf("second end = %+v, pending %d, woken %v", r, pending(), woken)
	}

	// Mail left after an ok end wakes the idle participant.
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "six"})
	if len(woken) != 1 {
		t.Fatalf("idle participant not woken: %v", woken)
	}

	// The daemon restarted: reconcile marks the session gone, then the adapter reconnects with the
	// same run and the turn ends it could not send. A queued ok end acks its turn; a turn with no
	// end sent is closed unacked, a late end of it acks nothing, and new mail wakes the participant
	// again.
	f.db.Exec(`UPDATE participants SET harness='pi', mode='interactive' WHERE id=?`, f.bob.ParticipantID)
	turn("p5a") // gets six; its end is queued
	if err := f.e.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Identify(ctx, f.bob, core.IdentifyArgs{RunID: f.bob.RunID,
		Ended: []core.EndedTurn{{Key: "p5a", Outcome: core.HarnessOutcomeOK}}}); err != nil {
		t.Fatal(err)
	}
	if pending() != 0 {
		t.Fatalf("queued ok end: pending %d; want six acked", pending())
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "seven"})
	turn("p5b") // gets seven; its end is lost
	if _, err := f.e.Identify(ctx, f.bob, core.IdentifyArgs{RunID: f.bob.RunID, Capabilities: []string{core.CapAbort}}); err != nil {
		t.Fatal(err)
	}
	end("p5b", core.HarnessOutcomeOK)
	woken = nil
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "eight"})
	if pending() != 2 || len(woken) != 1 {
		t.Fatalf("lost end: pending %d, woken %v; want seven and eight pending, a wake", pending(), woken)
	}

	// Regression (live test): an aborted turn that sends no end held back every later wake. Abort
	// closes it: its mail stays unacked and does not wake, new mail wakes.
	turn("p5c") // gets seven and eight
	woken = nil
	if _, err := f.e.Abort(ctx, core.AdminTarget{Target: "bob"}); err != nil {
		t.Fatal(err)
	}
	if pending() != 2 || len(woken) != 0 {
		t.Fatalf("abort: pending %d, woken %v; want seven and eight unacked, no wake", pending(), woken)
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "nine"})
	if len(woken) != 1 {
		t.Fatalf("mail after an abort: woken %v; want a wake", woken)
	}

	// Ack per model turn: the parts a finished model turn read (seen) are acked while the
	// turn goes on; seen under another turn's key acks nothing; a failed end then acks nothing more,
	// and the unseen part comes again.
	if r := turn("p5d"); r.Part != 1 { // seven, eight, nine
		t.Fatalf("turn_start part = %d; want 1", r.Part)
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "ten"})
	if r := ev(core.HarnessEventArgs{Event: core.HarnessToolBoundary, PromptID: "p5d"}); r.Part != 2 || !strings.Contains(r.Text, "ten") {
		t.Fatalf("boundary give = part %d %q; want part 2 with ten", r.Part, r.Text)
	}
	ev(core.HarnessEventArgs{Event: core.HarnessToolBoundary, PromptID: "other", Seen: 2})
	if pending() != 4 {
		t.Fatalf("seen under another key acked: pending %d", pending())
	}
	ev(core.HarnessEventArgs{Event: core.HarnessToolBoundary, PromptID: "p5d", Seen: 1})
	if pending() != 1 {
		t.Fatalf("seen 1: pending %d; want only ten left", pending())
	}
	end("p5d", core.HarnessOutcomeFailed)
	if r := turn("p5e"); pending() != 1 || !strings.Contains(r.Text, "ten") || strings.Contains(r.Text, "seven") {
		t.Fatalf("after a failed end: pending %d, next turn %q; want only ten again", pending(), r.Text)
	}
	end("p5e", core.HarnessOutcomeOK)

	// The harness restarted (new run): the old run's turn end is refused and acks nothing.
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "eleven"})
	turn("p6")
	if _, err := f.db.Exec(`UPDATE participants SET run_id='run-2' WHERE id=?`, f.bob.ParticipantID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.HarnessEvent(ctx, f.bob, core.HarnessEventArgs{Event: core.HarnessTurnEnd, PromptID: "p6",
		Outcome: core.HarnessOutcomeOK, Seen: 1}); code(err) != core.CodeUnauthorized || pending() != 1 {
		t.Fatalf("old run's end: %v, pending %d", err, pending())
	}
}

// A reconnect's mail check is not a turn (live 2026-10-01: every daemon restart showed an idle pi
// session as having just ended a turn). A turn_start that only asks for mail (wake) with nothing to
// give opens no batch and moves neither last_turn_end nor last_activity; with mail it is a turn; and
// a turn_start without it, a turn the human typed, is a turn even with no mail.
func TestWakeMailCheckIsNotATurn(t *testing.T) {
	f := newFixture(t, nil)
	const old = 1000
	stamps := func() (lastTurnEnd, lastActivity, batches int64) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT COALESCE(last_turn_end,0), last_activity,
			(SELECT COUNT(*) FROM batches) FROM participants WHERE id=?`,
			f.bob.ParticipantID).Scan(&lastTurnEnd, &lastActivity, &batches); err != nil {
			t.Fatal(err)
		}
		return
	}
	reset := func() {
		t.Helper()
		if _, err := f.db.Exec(`UPDATE participants SET last_turn_end=?, last_activity=?, state='idle' WHERE id=?`, old, old, f.bob.ParticipantID); err != nil {
			t.Fatal(err)
		}
	}
	ev := func(a core.HarnessEventArgs) core.HarnessEventResult {
		t.Helper()
		r, err := f.e.HarnessEvent(ctx, f.bob, a)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	reset()
	_, _, before := stamps()
	if r := ev(core.HarnessEventArgs{Event: core.HarnessTurnStart, PromptID: "w1", Wake: true}); r.Text != "" {
		t.Fatalf("a wake with no mail gave %q", r.Text)
	}
	if lte, la, n := stamps(); lte != old || la != old || n != before {
		t.Fatalf("after a wake with no mail: last_turn_end %d, last_activity %d, batches %d; want %d, %d, %d", lte, la, n, old, old, before)
	}
	// A turn the human typed: no mail and still a turn.
	ev(core.HarnessEventArgs{Event: core.HarnessTurnStart, PromptID: "h1"})
	ev(core.HarnessEventArgs{Event: core.HarnessTurnEnd, PromptID: "h1", Outcome: core.HarnessOutcomeOK})
	if lte, la, _ := stamps(); lte == old || la == old {
		t.Fatalf("a typed turn left last_turn_end %d, last_activity %d at the old value", lte, la)
	}
	// A wake with mail is a turn.
	reset()
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "hello"})
	if r := ev(core.HarnessEventArgs{Event: core.HarnessTurnStart, PromptID: "w2", Wake: true}); !strings.Contains(r.Text, "hello") {
		t.Fatalf("a wake with mail gave %q", r.Text)
	}
	ev(core.HarnessEventArgs{Event: core.HarnessTurnEnd, PromptID: "w2", Outcome: core.HarnessOutcomeOK})
	if lte, _, _ := stamps(); lte == old {
		t.Fatal("a wake with mail did not count as a turn")
	}
}

// Delivery policy: while a participant waits on a permission prompt its mail and wakes are held,
// and go out when the prompt ends (the next tool result, or the end of a pi ui prompt). An Esc
// leaves a turn with no end: idle closes it unacked, without a wake, and new mail wakes again.
func TestAdapterPermissionHoldAndIdle(t *testing.T) {
	var woken []string
	f := newFixture(t, nil, core.WithNotify(func(id string) { woken = append(woken, id) }))
	ev := func(a core.HarnessEventArgs) core.HarnessEventResult {
		t.Helper()
		r, err := f.e.HarnessEvent(ctx, f.bob, a)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	pending := func() int {
		var n int
		f.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE to_id=? AND acked_at IS NULL`, f.bob.ParticipantID).Scan(&n)
		return n
	}

	// A permission prompt mid-turn: mail waits; the tool result that ends the prompt gives it.
	ev(core.HarnessEventArgs{Event: core.HarnessTurnStart, PromptID: "p1"})
	ev(core.HarnessEventArgs{Event: core.HarnessPermission})
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "one"})
	if len(woken) != 0 {
		t.Fatalf("woken during a permission prompt: %v", woken)
	}
	if r := ev(core.HarnessEventArgs{Event: core.HarnessToolBoundary, PromptID: "p1"}); !strings.Contains(r.Text, "one") {
		t.Fatalf("tool result after the prompt: %q; want the held mail", r.Text)
	}
	ev(core.HarnessEventArgs{Event: core.HarnessTurnEnd, PromptID: "p1", Outcome: core.HarnessOutcomeOK})

	// Esc: the turn gets no end; idle closes it unacked and does not wake; new mail wakes.
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "two"})
	woken = nil
	ev(core.HarnessEventArgs{Event: core.HarnessTurnStart, PromptID: "p2"})
	ev(core.HarnessEventArgs{Event: core.HarnessIdle})
	if pending() != 1 || len(woken) != 0 {
		t.Fatalf("idle after Esc: pending %d, woken %v; want two unacked, no wake", pending(), woken)
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "three"})
	if len(woken) != 1 {
		t.Fatalf("mail after idle: woken %v; want a wake", woken)
	}

	// pi: a ui prompt while idle holds the wake; its end releases it.
	woken = nil
	if err := f.e.Presence(ctx, f.bob, core.PresenceArgs{Event: core.PresenceUIPromptStart}); err != nil {
		t.Fatal(err)
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "four"})
	if len(woken) != 0 {
		t.Fatalf("woken during a ui prompt: %v", woken)
	}
	if err := f.e.Presence(ctx, f.bob, core.PresenceArgs{Event: core.PresenceUIPromptEnd}); err != nil || len(woken) != 1 {
		t.Fatalf("ui prompt end: %v, woken %v; want the held wake", err, woken)
	}
}

// An Esc at a permission prompt sends no hook; the end an adapter sends for it (turn_end interrupted,
// no key) takes the participant out of awaiting_permission and closes the turn without acking its mail (#14),
// and does not wake it: the person took control (seen live: a wake 3 s after the Esc).
func TestInterruptedEndLeavesAPermissionPrompt(t *testing.T) {
	var woken []string
	f := newFixture(t, nil, core.WithNotify(func(id string) { woken = append(woken, id) }))
	ev := func(a core.HarnessEventArgs) {
		t.Helper()
		if _, err := f.e.HarnessEvent(ctx, f.bob, a); err != nil {
			t.Fatal(err)
		}
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "while it waits"})
	ev(core.HarnessEventArgs{Event: core.HarnessTurnStart, PromptID: "p1"})
	ev(core.HarnessEventArgs{Event: core.HarnessPermission})
	var state string
	f.db.QueryRow(`SELECT state FROM participants WHERE id=?`, f.bob.ParticipantID).Scan(&state)
	if state != "awaiting_permission" {
		t.Fatalf("setup: state %q", state)
	}
	woken = nil
	ev(core.HarnessEventArgs{Event: core.HarnessTurnEnd, Outcome: core.HarnessOutcomeIntr})
	var open, unacked int
	f.db.QueryRow(`SELECT state FROM participants WHERE id=?`, f.bob.ParticipantID).Scan(&state)
	f.db.QueryRow(`SELECT COUNT(*) FROM batches WHERE run_id=? AND ended_at IS NULL AND completed_at IS NULL`, f.bob.RunID).Scan(&open)
	f.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE to_id=? AND acked_at IS NULL`, f.bob.ParticipantID).Scan(&unacked)
	if state != "idle" || open != 0 || unacked != 1 || len(woken) != 0 {
		t.Fatalf("after the interrupted end: state %q, open batches %d, unacked %d, woken %v; want idle, 0, 1, none",
			state, open, unacked, woken)
	}
}

// The prompt hook can start a turn before the host's MCP connection identifies.
// Releasing permissions must deliver mail in that turn without queuing extra prompts.
func TestHostIdentifyDuringTurn(t *testing.T) {
	wakes := 0
	f := newFixture(t, nil, core.WithNotify(func(string) { wakes++ }))
	host := f.bob
	host.ByHost = true
	event := func(kind string) core.HarnessEventResult {
		t.Helper()
		r, err := f.e.HarnessEvent(ctx, host, core.HarnessEventArgs{
			Event: kind, PromptID: "active", Outcome: core.HarnessOutcomeOK,
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	identify := func() {
		t.Helper()
		if _, err := f.e.Identify(ctx, host, core.IdentifyArgs{Mode: "interactive"}); err != nil {
			t.Fatal(err)
		}
	}
	event(core.HarnessTurnStart)
	identify()
	delivered := 0
	for i := range 7 {
		f.send(t, f.alice, core.SendArgs{To: "bob", Body: "review ready"})
		for j := range 4 {
			event(core.HarnessPermission)
			if i == 1 && j == 0 {
				identify() // The host is still waiting for permission.
			}
			r := event(core.HarnessToolBoundary)
			delivered += strings.Count(r.Text, "review ready")
		}
	}
	if wakes != 0 || delivered != 7 {
		t.Fatalf("during turn: %d wakes, %d deliveries, want 0 and 7", wakes, delivered)
	}
	event(core.HarnessTurnEnd)
	if mail, err := f.e.Inbox(ctx, host, core.InboxArgs{}); err != nil || len(mail) != 0 {
		t.Fatalf("after completion: mail %v, error %v", mail, err)
	}
	f.send(t, f.alice, core.SendArgs{To: "bob", Body: "new task"})
	if wakes != 1 {
		t.Fatalf("idle: got %d wakes, want 1", wakes)
	}
}
