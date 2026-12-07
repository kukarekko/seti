package main

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	p "snakes-protocol/protocol"
)

func loopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("UDP sockets unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestLateSteerFromViewerIsAcknowledged(t *testing.T) {
	client := loopbackUDP(t)
	host := loopbackUDP(t)
	addr := client.LocalAddr().(*net.UDPAddr).AddrPort()
	g := testGame()
	g.add("host", netip.AddrPort{}, viewing, p.PlayerType_HUMAN, master)
	pl := g.add("viewer", addr, viewing, p.PlayerType_HUMAN, deputy)
	n := &node{unicast: &reader{conn: host}, now: time.Now()}
	n.reset("")
	n.key.name, n.self, n.leader, n.g = "test", 1, 1, g
	m := &p.GameMessage{
		GameName: proto.String("test"), MsgSeq: proto.Int64(7), ProtocolVersion: proto.Uint32(2),
		SenderId: pl.Id, ReceiverId: proto.Int32(n.self),
		Type: &p.GameMessage_Steer{Steer: &p.GameMessage_SteerMsg{Direction: p.Direction_UP.Enum()}},
	}
	n.fromPlayer(addr, m)

	client.SetReadDeadline(time.Now().Add(time.Second))
	var data [maxPacket]byte
	size, _, err := client.ReadFromUDP(data[:])
	if err != nil {
		t.Fatal(err)
	}
	ack := &p.GameMessage{}
	if err := proto.Unmarshal(data[:size], ack); err != nil {
		t.Fatal(err)
	}
	if ack.GetAck() == nil || ack.GetMsgSeq() != 7 || ack.GetReceiverId() != pl.GetId() || len(g.turns) != 0 {
		t.Fatalf("want an ACK without a queued turn, got %v and %v", ack, g.turns)
	}
}

func TestUnacknowledgedJoinDoesNotSearchForAnotherGame(t *testing.T) {
	client := loopbackUDP(t)
	now := time.Now()
	n := &node{in: make(chan packet, 8), unicast: receive(client, make(chan packet, 8), false), now: now}
	t.Cleanup(func() { n.unicast.close() })
	first := gameKey{"test", netip.MustParseAddrPort("192.0.2.1:9193")}
	sameName := gameKey{"test", netip.MustParseAddrPort("192.0.2.2:9193")}
	n.join(first, "player", playing, nil)
	n.catalog = map[gameKey]listing{sameName: {key: sameName, seen: now.Add(5 * time.Second)}}
	n.timers(now.Add(5 * time.Second))
	if n.joining != nil || n.key.name != "" || len(n.outgoing) != 0 || n.message != "Ведущий не подтвердил подключение за 5 секунд" {
		t.Fatalf("want a terminal Join timeout, got key %v, message %q", n.key, n.message)
	}
}
