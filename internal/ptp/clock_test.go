package ptp

import "testing"

func TestChangeRatePreservesPresentationTime(t *testing.T) {
	c := NewClock()
	c.SetAnchor(Anchor{Frame: 1000, MasterNs: 5_000_000_000, Rate: 44100})
	c.ChangeRate(45100, 48000)
	a, ok := c.Anchor()
	if !ok {
		t.Fatal("lost anchor")
	}
	if got, _ := a.MasterTime(45100); got != 6_000_000_000 {
		t.Fatalf("transition moved to %d", got)
	}
	if got, _ := a.MasterTime(93100); got != 7_000_000_000 {
		t.Fatalf("new rate not applied: %d", got)
	}
}

func TestClockUsesMatchingSyncReceiveTime(t *testing.T) {
	c := NewClock()
	h := Header{ClockID: [8]byte{1}, SourcePort: 2, Sequence: 3, CorrectionNs: 100}
	c.HandleSync(Message{Header: h}, 1_000_000_000)
	h.CorrectionNs = 200
	c.HandleFollowUp(Message{Header: h, Precise: Timestamp{Seconds: 1, Nanos: 500}}, 1_080_000_000)
	if offset, _ := c.Offset(); offset != 800 {
		t.Fatalf("offset = %d, want 800 ns independent of follow-up delay", offset)
	}
}

func TestClockJitterDoesNotAccumulateDrift(t *testing.T) {
	c := NewClock()
	for i := uint64(0); i < 1000; i++ {
		local := 10_000_000_000 + i*125_000_000
		delay := uint64(10_000_000)
		if i%2 == 0 {
			delay = 60_000_000
		}
		master := local + 1_000_000_000
		c.HandleFollowUp(Message{Precise: Timestamp{Seconds: master / 1_000_000_000, Nanos: uint32(master % 1_000_000_000)}}, local+delay)
	}
	offset, _ := c.Offset()
	if offset < 940_000_000 || offset > 990_000_000 {
		t.Fatalf("network jitter accumulated into clock drift: %d", offset)
	}
}

// followUp feeds n Follow_Up samples whose master time is local+offset.
func followUp(c *Clock, local uint64, offset int64, n int) uint64 {
	for i := 0; i < n; i++ {
		master := uint64(int64(local) + offset)
		c.HandleFollowUp(Message{Precise: Timestamp{Seconds: master / 1_000_000_000, Nanos: uint32(master % 1_000_000_000)}}, local)
		local += 125_000_000
	}
	return local
}

func TestHandleAnnounceWithoutOffsetClearsAnchor(t *testing.T) {
	c := NewClock()
	c.SetAnchor(Anchor{Frame: 100, MasterNs: 1_000_000_000, Rate: 44100})

	gm1 := [8]byte{1}
	c.HandleAnnounce(Message{Grandmaster: gm1}, 0)
	if _, ok := c.Anchor(); !ok {
		t.Fatal("anchor cleared on first Announce")
	}

	// No offset to the old master: the anchor cannot be placed in local
	// time, so a change of master discards it.
	gm2 := [8]byte{2}
	c.HandleAnnounce(Message{Grandmaster: gm2}, masterHold)
	if _, ok := c.Anchor(); ok {
		t.Fatal("unsynchronized anchor retained across grandmaster change")
	}
	if got := c.Info().MasterID; got != gm2 {
		t.Fatalf("masterID = %x, want %x", got, gm2)
	}
}

// Speakers joining a group can elect a new grandmaster mid-stream. The
// sender does not re-anchor, so frames must keep their presentation times.
func TestGrandmasterChangeCarriesAnchor(t *testing.T) {
	c := NewClock()
	gm1, gm2 := [8]byte{1}, [8]byte{2}
	var events []MasterChange
	c.SetMasterChangeHandler(func(e MasterChange) { events = append(events, e) })
	c.HandleAnnounce(Message{Grandmaster: gm1}, 100_000_000_000)
	local := followUp(c, 100_000_000_000, 5_000_000_000, 4)
	c.SetAnchor(Anchor{Frame: 1000, MasterNs: 106_000_000_000, Rate: 48000, ClockID: gm1})
	due, ok := c.FrameLocalTime(49000) // one second after the anchor frame
	if !ok || due != 102_000_000_000 {
		t.Fatalf("FrameLocalTime before change = %d, %v", due, ok)
	}

	// The new master is kept out while the old one still announces.
	c.HandleAnnounce(Message{Grandmaster: gm2}, 100_000_000_000+masterHold-1)
	if len(events) != 0 {
		t.Fatalf("switched while the old master was announcing: %+v", events)
	}
	c.HandleAnnounce(Message{Grandmaster: gm2}, 100_000_000_000+masterHold)
	if _, ok := c.Offset(); ok {
		t.Fatal("offset retained across grandmaster change")
	}
	if got, ok := c.FrameLocalTime(49000); !ok || got != due {
		t.Fatalf("FrameLocalTime after change = %d, %v; want %d, true", got, ok, due)
	}
	if len(events) != 1 || events[0] != (MasterChange{From: gm1, To: gm2, Carried: true}) {
		t.Fatalf("master change events = %+v", events)
	}

	// The new master has an unrelated epoch. Until its offset settles the
	// carried local time stands; afterwards the anchor is in its epoch.
	local = followUp(c, local, -40_000_000_000, rebaseSamples-1)
	if a, _ := c.Anchor(); a.ClockID != gm1 {
		t.Fatal("anchor rebased before the new offset settled")
	}
	if got, ok := c.FrameLocalTime(49000); !ok || got != due {
		t.Fatalf("FrameLocalTime while settling = %d, %v; want %d", got, ok, due)
	}
	followUp(c, local, -40_000_000_000, 1)
	a, ok := c.Anchor()
	if !ok || a.ClockID != gm2 || a.Frame != 1000 || a.MasterNs != 101_000_000_000-40_000_000_000 {
		t.Fatalf("rebased anchor = %+v, %v", a, ok)
	}
	if got, ok := c.FrameLocalTime(49000); !ok || got != due {
		t.Fatalf("FrameLocalTime after rebase = %d, %v; want %d", got, ok, due)
	}
}

// A brief switch to another master and back must not convert the carried
// anchor twice, and a new anchor from the sender replaces it.
func TestGrandmasterFlapKeepsCarriedAnchor(t *testing.T) {
	c := NewClock()
	gm1, gm2 := [8]byte{1}, [8]byte{2}
	c.HandleAnnounce(Message{Grandmaster: gm1}, 0)
	local := followUp(c, 100_000_000_000, 5_000_000_000, 4)
	c.SetAnchor(Anchor{Frame: 0, MasterNs: 106_000_000_000, Rate: 48000})
	due, _ := c.FrameLocalTime(0)

	c.HandleAnnounce(Message{Grandmaster: gm2}, masterHold)
	local = followUp(c, local, 9_000_000_000, 2)
	c.HandleAnnounce(Message{Grandmaster: gm1}, 2*masterHold)
	if got, ok := c.FrameLocalTime(0); !ok || got != due {
		t.Fatalf("FrameLocalTime after flap = %d, %v; want %d", got, ok, due)
	}

	c.SetAnchor(Anchor{Frame: 0, MasterNs: 107_000_000_000, Rate: 48000})
	if _, ok := c.FrameLocalTime(0); ok {
		t.Fatal("new anchor scheduled before the new master's offset")
	}
	followUp(c, local, 5_000_000_000, 1)
	if got, ok := c.FrameLocalTime(0); !ok || got != 102_000_000_000 {
		t.Fatalf("FrameLocalTime of new anchor = %d, %v", got, ok)
	}
}

// A source whose time jumps must move the offset at once instead of averaging
// toward the new time base for many seconds, during which every block plays
// at the wrong time. An anchor that was playing keeps its local time.
func TestClockStepsToNewTimeBase(t *testing.T) {
	c := NewClock()
	var steps []Step
	c.SetStepHandler(func(s Step) { steps = append(steps, s) })
	c.HandleAnnounce(Message{Grandmaster: [8]byte{1}}, 0)
	local := followUp(c, 100_000_000_000, 50_000_000_000_000, 8) // 50,000 s ahead
	c.SetAnchor(Anchor{Frame: 0, MasterNs: 50_101_000_000_000, Rate: 48000})
	if due, _ := c.FrameLocalTime(0); due != 101_000_000_000 {
		t.Fatalf("due before step = %d", due)
	}
	local = followUp(c, local, 5_000_000_000, stepConfirm-1)
	if offset, _ := c.Offset(); offset != 50_000_000_000_000 {
		t.Fatalf("offset moved before the jump was confirmed: %d", offset)
	}
	local = followUp(c, local, 5_000_000_000, 1)
	if offset, _ := c.Offset(); offset != 5_000_000_000 {
		t.Fatalf("offset after step = %d, want 5s", offset)
	}
	if len(steps) != 1 || steps[0] != (Step{FromNs: 50_000_000_000_000, ToNs: 5_000_000_000, Carried: true}) {
		t.Fatalf("steps = %+v", steps)
	}
	if due, ok := c.FrameLocalTime(0); !ok || due != 101_000_000_000 {
		t.Fatalf("due after step = %d, %v; want 101s", due, ok)
	}
	followUp(c, local, 5_000_000_000, rebaseSamples)
	if a, _ := c.Anchor(); a.MasterNs != 106_000_000_000 {
		t.Fatalf("anchor after rebase = %+v, want 106s in the new time base", a)
	}
	if due, ok := c.FrameLocalTime(0); !ok || due != 101_000_000_000 {
		t.Fatalf("due after rebase = %d, %v; want 101s", due, ok)
	}
}

// A sender that is its own grandmaster starts following another clock
// mid-stream. Its Sync moves to that clock's epoch at once; its Announce names
// the new grandmaster, which takes over after masterHold. The sender does not
// send another anchor, so the frames keep their local times throughout.
func TestSourceJoiningAnotherGrandmasterKeepsSchedule(t *testing.T) {
	c := NewClock()
	sender, other := [8]byte{1}, [8]byte{2}
	var steps []Step
	var changes []MasterChange
	c.SetStepHandler(func(s Step) { steps = append(steps, s) })
	c.SetMasterChangeHandler(func(e MasterChange) { changes = append(changes, e) })

	local := uint64(100_000_000_000)
	announce(c, sender, local)
	const own = 2_500_000_000_000_000 // the sender's clock has run for 29 days
	local = followUpFrom(c, sender, local, own, 8)
	c.SetAnchor(Anchor{Frame: 1000, MasterNs: 101_000_000_000 + own, Rate: 44100, ClockID: sender})
	const frame = 1000 + 44100 // plays at local 102s
	check := func(when string) {
		t.Helper()
		if due, ok := c.FrameLocalTime(frame); !ok || due != 102_000_000_000 {
			t.Fatalf("FrameLocalTime %s = %d, %v; want 102s", when, due, ok)
		}
	}
	check("before")

	const epoch = 5_000_000_000 // the other clock started much later
	relayed := Message{Header: Header{ClockID: sender}, Grandmaster: other}
	announce(c, sender, local)
	left := local
	local = followUpFrom(c, sender, local, epoch, stepConfirm-1)
	check("before the step is confirmed")
	c.HandleAnnounce(relayed, local)
	local = followUpFrom(c, sender, local, epoch, 1)
	if len(steps) != 1 || !steps[0].Carried {
		t.Fatalf("steps = %+v, want one that carried the anchor", steps)
	}
	check("after the step")

	// The offset settles before the sender's own grandmaster times out.
	local = followUpFrom(c, sender, local, epoch, rebaseSamples)
	if a, _ := c.Anchor(); a.MasterNs != 101_000_000_000+epoch {
		t.Fatalf("anchor after rebase = %+v", a)
	}
	check("after the rebase")
	if len(changes) != 0 {
		t.Fatalf("grandmaster changed inside masterHold: %+v", changes)
	}

	c.HandleAnnounce(relayed, left+masterHold)
	if len(changes) != 1 || changes[0] != (MasterChange{From: sender, To: other, Carried: true}) {
		t.Fatalf("master changes = %+v", changes)
	}
	check("after the grandmaster change")
	followUpFrom(c, sender, left+masterHold, epoch, rebaseSamples)
	if a, _ := c.Anchor(); a.ClockID != other || a.MasterNs != 101_000_000_000+epoch {
		t.Fatalf("anchor on the new grandmaster = %+v", a)
	}
	check("on the new grandmaster")
	if len(steps) != 1 {
		t.Fatalf("steps = %+v", steps)
	}
}

// The grandmaster change can also land before the stepped offset settles.
func TestGrandmasterChangeWhileStepIsCarried(t *testing.T) {
	c := NewClock()
	sender, other := [8]byte{1}, [8]byte{2}
	local := uint64(100_000_000_000)
	announce(c, sender, local)
	local = followUpFrom(c, sender, local, 5_000_000_000, 8)
	c.SetAnchor(Anchor{Frame: 0, MasterNs: 106_000_000_000, Rate: 48000, ClockID: sender})

	const epoch = 7_000_000_000_000
	local = followUpFrom(c, sender, local, epoch, stepConfirm+2)
	c.HandleAnnounce(Message{Header: Header{ClockID: sender}, Grandmaster: other}, 100_000_000_000+masterHold)
	if got := c.Info().MasterID; got != other {
		t.Fatalf("master = %x, want %x", got, other)
	}
	for range 2 * rebaseSamples {
		if due, ok := c.FrameLocalTime(0); !ok || due != 101_000_000_000 {
			t.Fatalf("FrameLocalTime = %d, %v; want 101s", due, ok)
		}
		local = followUpFrom(c, sender, local, epoch, 1)
	}
	if a, _ := c.Anchor(); a.ClockID != other || a.MasterNs != 101_000_000_000+epoch {
		t.Fatalf("anchor on the new grandmaster = %+v", a)
	}
}

// An anchor that arrives while the Sync source is still in a time base of its
// own only fits the grandmaster's. The step that brings the source onto it is
// what makes the anchor right, so it must not be carried.
func TestStepOntoAnchorTimeBaseIsNotCarried(t *testing.T) {
	c := NewClock()
	gm, relay := [8]byte{1}, [8]byte{2}
	var steps []Step
	c.SetStepHandler(func(s Step) { steps = append(steps, s) })
	local := uint64(100_000_000_000)
	c.HandleAnnounce(Message{Header: Header{ClockID: relay}, Grandmaster: gm}, local)
	local = followUpFrom(c, relay, local, 7_000_000_000_000, 8)
	c.SetAnchor(Anchor{Frame: 0, MasterNs: 106_000_000_000, Rate: 48000, ClockID: gm})

	followUpFrom(c, relay, local, 5_000_000_000, stepConfirm)
	if len(steps) != 1 || steps[0].Carried {
		t.Fatalf("steps = %+v, want one that left the anchor alone", steps)
	}
	if due, ok := c.FrameLocalTime(0); !ok || due != 101_000_000_000 {
		t.Fatalf("FrameLocalTime = %d, %v; want 101s", due, ok)
	}
}

// A delay burst long enough to step the offset steps back when it clears.
// The anchor stays in the grandmaster's time, so no error outlives the burst.
func TestDelayBurstStepLeavesAnchor(t *testing.T) {
	c := NewClock()
	var steps []Step
	c.SetStepHandler(func(s Step) { steps = append(steps, s) })
	local := followUp(c, 100_000_000_000, 1_000_000_000, 8)
	anchor := Anchor{Frame: 0, MasterNs: 102_000_000_000, Rate: 48000}
	c.SetAnchor(anchor)

	local = followUp(c, local, 1_000_000_000-400_000_000, stepConfirm) // 400 ms late
	local = followUp(c, local, 1_000_000_000, stepConfirm)
	if len(steps) != 2 || steps[0].Carried || steps[1].Carried {
		t.Fatalf("steps = %+v, want two that left the anchor alone", steps)
	}
	followUp(c, local, 1_000_000_000, rebaseSamples)
	if a, _ := c.Anchor(); a != anchor {
		t.Fatalf("anchor = %+v, want %+v", a, anchor)
	}
	if due, ok := c.FrameLocalTime(0); !ok || due != 101_000_000_000 {
		t.Fatalf("FrameLocalTime = %d, %v; want 101s", due, ok)
	}
}

// A rate change moves the anchor to the transition frame, which may play
// long after the anchor arrived. A later step still carries it.
func TestStepAfterRateChangeCarriesAnchor(t *testing.T) {
	c := NewClock()
	local := followUp(c, 100_000_000_000, 5_000_000_000, 8)
	c.SetAnchor(Anchor{Frame: 1000, MasterNs: 106_000_000_000, Rate: 44100})
	const transition = 1000 + 60*44100 // plays at local 161s
	c.ChangeRate(transition, 48000)

	followUp(c, local, 7_000_000_000_000, stepConfirm)
	if due, ok := c.FrameLocalTime(transition + 48000); !ok || due != 162_000_000_000 {
		t.Fatalf("FrameLocalTime = %d, %v; want 162s", due, ok)
	}
}

// Delay spikes shorter than stepConfirm samples must neither step nor pull
// the average.
func TestClockIgnoresDelaySpikes(t *testing.T) {
	c := NewClock()
	c.SetStepHandler(func(s Step) { t.Fatalf("stepped on a delay spike: %+v", s) })
	local := followUp(c, 100_000_000_000, 1_000_000_000, 8)
	for range 20 {
		local = followUp(c, local, 1_000_000_000-400_000_000, stepConfirm-1) // 400 ms late
		local = followUp(c, local, 1_000_000_000, 1)
	}
	if offset, _ := c.Offset(); offset != 1_000_000_000 {
		t.Fatalf("delay spikes moved the offset to %d", offset)
	}
}

// stallBurst feeds the Follow_Up samples a sender spaced 125 ms apart from
// local time sent on, all delivered together once the link recovers after
// stall. It returns the local time of the next sample on the working link.
func stallBurst(c *Clock, sent uint64, offset int64, stall uint64) uint64 {
	arrive := sent + stall
	for ; sent < arrive; sent += 125_000_000 {
		master := uint64(int64(sent) + offset)
		c.HandleFollowUp(Message{Precise: Timestamp{Seconds: master / 1_000_000_000, Nanos: uint32(master % 1_000_000_000)}}, arrive)
		arrive += 200_000 // the backlog is read in well under a millisecond each
	}
	return sent
}

// A link that stalls for seconds delivers the Sync messages it held in one
// burst. Their offsets start a stall late and climb 125 ms a sample, which is
// no time base to step to: the schedule has to stay where it was.
func TestClockIgnoresStallBursts(t *testing.T) {
	const offset = 1_000_000_000
	for _, stall := range []uint64{600_000_000, 2_837_000_000, 3_737_000_000, 9_957_000_000} {
		c := NewClock()
		c.SetStepHandler(func(s Step) { t.Fatalf("%d ms stall stepped the clock: %+v", stall/1_000_000, s) })
		local := followUp(c, 100_000_000_000, offset, 8)
		c.SetAnchor(Anchor{Frame: 0, MasterNs: 102_000_000_000, Rate: 48000})
		for range 5 {
			local = stallBurst(c, local, offset, stall)
			// The last one or two of the burst are late by less than
			// stepThreshold and are averaged like any jitter.
			if got, _ := c.Offset(); abs(got-offset) > 50_000_000 {
				t.Fatalf("%d ms stall moved the offset by %d ms", stall/1_000_000, (got-offset)/1_000_000)
			}
			local = followUp(c, local, offset, 40)
			if got, _ := c.Offset(); abs(got-offset) > 1_000_000 {
				t.Fatalf("offset still %d us off 5 s after a %d ms stall", (got-offset)/1000, stall/1_000_000)
			}
		}
		if due, ok := c.FrameLocalTime(0); !ok || abs(int64(due)-101_000_000_000) > 1_000_000 {
			t.Fatalf("FrameLocalTime after %d ms stalls = %d, %v; want 101s", stall/1_000_000, due, ok)
		}
	}
}

// A real step is followed through ordinary jitter, and through a stall that
// delivers the old time base's last samples together with the new one's.
func TestClockStepsThroughJitterAndStall(t *testing.T) {
	c := NewClock()
	var steps []Step
	c.SetStepHandler(func(s Step) { steps = append(steps, s) })
	local := followUp(c, 100_000_000_000, 1_000_000_000, 8)
	local = stallBurst(c, local, 5_000_000_000, 3_000_000_000)
	if len(steps) != 0 {
		t.Fatalf("stepped inside the burst: %+v", steps)
	}
	for i := range stepConfirm {
		delay := uint64(10_000_000)
		if i%2 == 0 {
			delay = 50_000_000
		}
		master := local + 5_000_000_000
		c.HandleFollowUp(Message{Precise: Timestamp{Seconds: master / 1_000_000_000, Nanos: uint32(master % 1_000_000_000)}}, local+delay)
		local += 125_000_000
	}
	if len(steps) != 1 {
		t.Fatalf("steps = %+v, want one", steps)
	}
	if got, _ := c.Offset(); abs(got-5_000_000_000) > 50_000_000 {
		t.Fatalf("offset after the step = %d", got)
	}
}

// The first Announce may come from a group member relaying the grandmaster.
// Once the grandmaster announces, its own Sync drives the offset.
func TestClockPrefersGrandmasterSync(t *testing.T) {
	c := NewClock()
	gm, relay := [8]byte{1}, [8]byte{2}
	var changes []SourceChange
	c.SetSourceChangeHandler(func(e SourceChange) { changes = append(changes, e) })
	sample := func(from [8]byte, local uint64, offset int64) {
		master := uint64(int64(local) + offset)
		h := Header{ClockID: from}
		c.HandleFollowUp(Message{Header: h, Precise: Timestamp{Seconds: master / 1_000_000_000, Nanos: uint32(master % 1_000_000_000)}}, local)
	}
	c.HandleAnnounce(Message{Header: Header{ClockID: relay}, Grandmaster: gm}, 0)
	sample(relay, 100_000_000_000, 7_000_000_000)
	sample(gm, 100_000_000_000, 3_000_000_000)
	if offset, _ := c.Offset(); offset != 7_000_000_000 {
		t.Fatalf("offset = %d, want the relay's until the grandmaster announces", offset)
	}
	c.HandleAnnounce(Message{Header: Header{ClockID: relay}, Grandmaster: gm}, 0)
	if len(changes) != 0 {
		t.Fatalf("relay announce changed the source: %+v", changes)
	}
	c.HandleAnnounce(Message{Header: Header{ClockID: gm}, Grandmaster: gm}, 0)
	if len(changes) != 1 || changes[0] != (SourceChange{From: relay, To: gm}) {
		t.Fatalf("source changes = %+v", changes)
	}
	for i := range uint64(stepConfirm) {
		sample(relay, 101_000_000_000+i, 7_000_000_000)
		sample(gm, 101_000_000_000+i, 3_000_000_000)
	}
	if offset, _ := c.Offset(); offset != 3_000_000_000 {
		t.Fatalf("offset = %d, want the grandmaster's", offset)
	}
	c.HandleAnnounce(Message{Header: Header{ClockID: gm}, Grandmaster: gm}, 0)
	if len(changes) != 1 {
		t.Fatalf("repeated grandmaster announce changed the source again: %+v", changes)
	}
}

// followUpFrom feeds n Follow_Up samples from clock src whose master time is
// local+offset.
func followUpFrom(c *Clock, src [8]byte, local uint64, offset int64, n int) uint64 {
	for i := 0; i < n; i++ {
		master := uint64(int64(local) + offset)
		c.HandleFollowUp(Message{Header: Header{ClockID: src}, Precise: Timestamp{Seconds: master / 1_000_000_000, Nanos: uint32(master % 1_000_000_000)}}, local)
		local += 125_000_000
	}
	return local
}

// announce sends an Announce from grandmaster gm itself.
func announce(c *Clock, gm [8]byte, local uint64) {
	c.HandleAnnounce(Message{Header: Header{ClockID: gm}, Grandmaster: gm}, local)
}

// Two senders playing to their own groups on one network each multicast a
// grandmaster. The first one heard stays selected while it announces.
func TestClockKeepsAnnouncingGrandmaster(t *testing.T) {
	c := NewClock()
	gm1, gm2 := [8]byte{1}, [8]byte{2}
	var events []MasterChange
	c.SetMasterChangeHandler(func(e MasterChange) { events = append(events, e) })
	local := uint64(100_000_000_000)
	for range 40 {
		announce(c, gm1, local)
		announce(c, gm2, local+125_000_000)
		followUpFrom(c, gm1, local, 5_000_000_000, 1)
		followUpFrom(c, gm2, local, -48_000_000_000_000, 1)
		local += 250_000_000
	}
	if len(events) != 0 {
		t.Fatalf("master changes = %+v", events)
	}
	if offset, ok := c.Offset(); !ok || offset != 5_000_000_000 {
		t.Fatalf("offset = %d, %v; want the first grandmaster's", offset, ok)
	}
}

// The sender's anchor names its grandmaster. When another group's was
// selected first, the anchor switches to it at once and keeps it.
func TestAnchorSelectsItsTimeline(t *testing.T) {
	c := NewClock()
	other, sender := [8]byte{1}, [8]byte{2}
	var events []MasterChange
	c.SetMasterChangeHandler(func(e MasterChange) { events = append(events, e) })
	local := uint64(100_000_000_000)
	announce(c, other, local)
	announce(c, sender, local+125_000_000)
	local = followUpFrom(c, other, local, -48_000_000_000_000, 4)

	c.SetAnchor(Anchor{Frame: 0, MasterNs: 106_000_000_000, Rate: 48000, ClockID: sender})
	if len(events) != 1 || events[0] != (MasterChange{From: other, To: sender, AnchorTimeline: true}) {
		t.Fatalf("master changes = %+v", events)
	}
	if _, ok := c.FrameLocalTime(0); ok {
		t.Fatal("anchor scheduled with the other grandmaster's offset")
	}
	local = followUpFrom(c, other, local, -48_000_000_000_000, 1)
	local = followUpFrom(c, sender, local, 5_000_000_000, 1)
	if due, ok := c.FrameLocalTime(0); !ok || due != 101_000_000_000 {
		t.Fatalf("FrameLocalTime = %d, %v; want 101s", due, ok)
	}

	// The other grandmaster keeps announcing, across sessions too.
	c.ClearAnchor()
	for range 20 {
		announce(c, other, local)
		announce(c, sender, local+125_000_000)
		local = followUpFrom(c, other, local, -48_000_000_000_000, 1)
		local = followUpFrom(c, sender, local, 5_000_000_000, 1)
	}
	if len(events) != 1 {
		t.Fatalf("master changes = %+v", events)
	}
	if offset, _ := c.Offset(); offset != 5_000_000_000 {
		t.Fatalf("offset = %d, want the sender's", offset)
	}
}

// An anchor for a grandmaster nobody announces leaves the selection alone.
func TestAnchorForSilentTimelineKeepsMaster(t *testing.T) {
	c := NewClock()
	gm := [8]byte{1}
	announce(c, gm, 100_000_000_000)
	followUpFrom(c, gm, 100_000_000_000, 5_000_000_000, 1)
	c.SetAnchor(Anchor{Frame: 0, MasterNs: 106_000_000_000, Rate: 48000, ClockID: [8]byte{9}})
	if got := c.Info().MasterID; got != gm {
		t.Fatalf("master = %x, want %x", got, gm)
	}
	if _, ok := c.Offset(); !ok {
		t.Fatal("offset dropped for an unannounced timeline")
	}
}

// When the sender's grandmaster falls silent another takes over, and the
// sender's grandmaster takes back over as soon as it announces again.
func TestTimelineReclaimsMaster(t *testing.T) {
	c := NewClock()
	gm1, gm2 := [8]byte{1}, [8]byte{2}
	local := uint64(100_000_000_000)
	announce(c, gm1, local)
	c.SetAnchor(Anchor{Frame: 0, MasterNs: 106_000_000_000, Rate: 48000, ClockID: gm1})
	announce(c, gm2, local+masterHold)
	if got := c.Info().MasterID; got != gm2 {
		t.Fatalf("master = %x, want %x after the timeline went quiet", got, gm2)
	}
	announce(c, gm2, local+masterHold+125_000_000)
	announce(c, gm1, local+masterHold+250_000_000)
	if got := c.Info().MasterID; got != gm1 {
		t.Fatalf("master = %x, want the timeline %x back", got, gm1)
	}
}

func TestChangeRateWhileCarried(t *testing.T) {
	c := NewClock()
	c.HandleAnnounce(Message{Grandmaster: [8]byte{1}}, 0)
	followUp(c, 100_000_000_000, 5_000_000_000, 1)
	c.SetAnchor(Anchor{Frame: 1000, MasterNs: 106_000_000_000, Rate: 44100})
	c.HandleAnnounce(Message{Grandmaster: [8]byte{2}}, masterHold)
	c.ChangeRate(45100, 48000) // the transition frame plays at local 102s
	if got, ok := c.FrameLocalTime(45100 + 48000); !ok || got != 103_000_000_000 {
		t.Fatalf("FrameLocalTime after carried rate change = %d, %v", got, ok)
	}
}
