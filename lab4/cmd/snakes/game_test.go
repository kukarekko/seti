package main

import (
	"net/netip"
	"testing"

	"google.golang.org/protobuf/proto"
	p "snakes-protocol/protocol"
)

func testGame() *game {
	return &game{
		config: &p.GameConfig{Width: proto.Int32(10), Height: proto.Int32(10), FoodStatic: proto.Int32(0)},
		next:   1, foods: make(map[cell]bool), turns: make(map[int32]p.Direction),
	}
}

func TestSimultaneousHeadsInFood(t *testing.T) {
	g := testGame()
	a := g.add("A", netip.AddrPort{}, viewing, p.PlayerType_HUMAN, master)
	b := g.add("B", netip.MustParseAddrPort("127.0.0.1:3000"), viewing, p.PlayerType_HUMAN, deputy)
	a.Status, b.Status = playing.Enum(), playing.Enum()
	g.snakes = []snake{
		{a.GetId(), p.Direction_RIGHT, []cell{{1, 1}, {0, 1}}},
		{b.GetId(), p.Direction_LEFT, []cell{{3, 1}, {4, 1}}},
	}
	g.foods[cell{2, 1}] = true
	g.tick()
	if len(g.snakes) != 0 || len(g.foods) != 0 || a.GetStatus() != viewing || b.GetStatus() != viewing {
		t.Fatal("both snakes must die after eating the same food")
	}
	if a.GetScore() != 2 || b.GetScore() != 2 || a.GetRole() != master || b.GetRole() != deputy {
		t.Fatal("both participants must keep their network role and score for food and collision")
	}
}

func TestSnapshotPreservesWrappedBody(t *testing.T) {
	g := testGame()
	a := g.add("A", netip.AddrPort{}, viewing, p.PlayerType_HUMAN, master)
	a.Status = playing.Enum()
	body := []cell{{0, 0}, {9, 0}, {8, 0}, {8, 9}, {7, 9}}
	g.snakes = []snake{{a.GetId(), p.Direction_RIGHT, body}}
	sender := netip.MustParseAddrPort("192.0.2.1:9000")
	state := g.snapshot(a.GetId())
	if points := state.Snakes[0].Points; len(points) != 4 || points[1].GetX() != -2 || points[2].GetY() != -1 {
		t.Fatalf("unexpected encoded body: %v", points)
	}
	restored := decode(g.config, state, a.GetId(), sender)
	if restored == nil || !proto.Equal(restored.snapshot(a.GetId()), state) {
		t.Fatal("snapshot did not round-trip")
	}
}

func TestInvalidSteerKeepsPreviousTurn(t *testing.T) {
	g := testGame()
	a := g.add("A", netip.AddrPort{}, viewing, p.PlayerType_HUMAN, master)
	a.Status = playing.Enum()
	g.snakes = []snake{{a.GetId(), p.Direction_RIGHT, []cell{{1, 1}, {0, 1}}}}
	if !g.steer(a.GetId(), p.Direction_UP) || g.steer(a.GetId(), p.Direction_LEFT) {
		t.Fatal("only the turn away from the neck should be accepted")
	}
	g.tick()
	if got := g.snakes[0].body[0]; got != (cell{1, 0}) {
		t.Fatalf("head = %v, want (1,0)", got)
	}
}

func TestReplyWindowHandlesReordering(t *testing.T) {
	w := &replyWindow{high: -1, replies: make(map[int64]cachedReply)}
	message := func(seq int64) *p.GameMessage {
		return &p.GameMessage{MsgSeq: proto.Int64(seq), ProtocolVersion: proto.Uint32(2),
			Type: &p.GameMessage_Leave{Leave: &p.GameMessage_LeaveMsg{}}}
	}
	ack := &p.GameMessage{ProtocolVersion: proto.Uint32(2), Type: &p.GameMessage_Ack{Ack: &p.GameMessage_AckMsg{}}}
	w.remember(message(1), ack)
	w.remember(message(1024), ack)
	w.remember(message(512), ack)
	if w.high != 1024 || len(w.replies) != 3 {
		t.Fatal("out-of-order leave must be retained inside the window")
	}
	w.remember(message(1025), ack)
	if _, found := w.replies[1]; found {
		t.Fatal("old reply must be evicted at the window boundary")
	}
	if cached := w.replies[512]; cached.response != ack || cached.request != fingerprint(message(512)) {
		t.Fatal("cached reply must match the original request")
	}
}

func TestAnyNormalPeerIsAssignedDeputy(t *testing.T) {
	g := testGame()
	host := g.add("host", netip.AddrPort{}, viewing, p.PlayerType_HUMAN, master)
	robot := g.add("robot", netip.MustParseAddrPort("192.0.2.2:9000"), viewing, p.PlayerType_ROBOT, normal)
	n := &node{g: g}
	if n.assignDeputy() != robot || robot.GetRole() != deputy {
		t.Fatal("the first NORMAL peer must become deputy even if it is a robot")
	}
	sender := netip.MustParseAddrPort("192.0.2.1:9000")
	if decode(g.config, g.snapshot(host.GetId()), host.GetId(), sender) == nil {
		t.Fatal("a roster with a robot deputy must decode cleanly")
	}
	human := g.add("human", netip.MustParseAddrPort("192.0.2.3:9000"), viewing, p.PlayerType_HUMAN, normal)
	if n.assignDeputy() != nil || human.GetRole() != normal {
		t.Fatal("no second deputy must be assigned while a deputy exists")
	}
	g.remove(robot.GetId())
	if n.assignDeputy() != human || human.GetRole() != deputy {
		t.Fatal("the remaining NORMAL peer must replace a departing deputy")
	}
}