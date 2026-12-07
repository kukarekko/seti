package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"net"
	"net/netip"
	"sort"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"
	p "snakes-protocol/protocol"
)

const (
	retry        = 100 * time.Millisecond
	silence      = time.Second
	expiry       = 3 * time.Second
	maxPacket    = 1200
	windowSize   = 1024
	maxEndpoints = 128
)

var group = netip.MustParseAddrPort("239.192.0.4:9193")

type packet struct {
	data      []byte
	from      netip.AddrPort
	socket    *net.UDPConn
	multicast bool
}
type reader struct {
	conn       *net.UDPConn
	stop, done chan struct{}
}

func receive(conn *net.UDPConn, out chan<- packet, multicast bool) *reader {
	r := &reader{conn, make(chan struct{}), make(chan struct{})}
	go func() {
		defer close(r.done)
		var buf [maxPacket + 1]byte
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf[:])
			if err != nil {
				return
			}
			if n > maxPacket {
				continue
			}
			select {
			case out <- packet{append([]byte(nil), buf[:n]...), from, conn, multicast}:
			case <-r.stop:
				return
			}
		}
	}()
	return r
}
func (r *reader) close() {
	if r != nil {
		close(r.stop)
		r.conn.Close()
		<-r.done
	}
}

type multicastInterface struct {
	index   int32
	address [4]byte
}

func multicastInterfaces() []multicastInterface {
	list, _ := net.Interfaces()
	var result []multicastInterface
	for _, it := range list {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagMulticast == 0 {
			continue
		}
		addresses, _ := it.Addrs()
		for _, a := range addresses {
			prefix, err := netip.ParsePrefix(a.String())
			if err == nil && prefix.Addr().Is4() {
				result = append(result, multicastInterface{int32(it.Index), prefix.Addr().As4()})
				break
			}
		}
	}
	return result
}
func openMulticast(interfaces []multicastInterface) (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		err := raw.Control(func(fd uintptr) {
			optionErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		})
		if err != nil {
			return err
		}
		return optionErr
	}}
	conn, err := lc.ListenPacket(context.Background(), "udp4", group.String())
	if err != nil {
		return nil, err
	}
	udp := conn.(*net.UDPConn)
	raw, err := udp.SyscallConn()
	if err != nil {
		udp.Close()
		return nil, err
	}
	raw.Control(func(fd uintptr) {
		for _, it := range interfaces {
			req := syscall.IPMreqn{Multiaddr: group.Addr().As4(), Address: it.address, Ifindex: it.index}
			syscall.SetsockoptIPMreqn(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &req)
		}
	})
	return udp, nil
}

type gameKey struct {
	name string
	addr netip.AddrPort
}
type listing struct {
	key           gameKey
	info          *p.GameAnnouncement
	seen          time.Time
	lan, internet bool
}
type replyWindow struct {
	high    int64
	replies map[int64]cachedReply
	until   time.Time
}

type cachedReply struct {
	request  [32]byte
	response *p.GameMessage
}

func fingerprint(m *p.GameMessage) [32]byte {
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	return sha256.Sum256(data)
}

func (w *replyWindow) remember(in, reply *p.GameMessage) {
	seq := in.GetMsgSeq()
	if seq > w.high {
		w.high = seq
		for number := range w.replies {
			if number <= seq-windowSize {
				delete(w.replies, number)
			}
		}
	}
	w.replies[seq] = cachedReply{fingerprint(in), reply}
}

type link struct {
	seen, sent    time.Time
	steer, status int64
}
type pending struct {
	addr netip.AddrPort
	msg  *p.GameMessage
	sent time.Time
}
type joining struct {
	request                              *p.GameMessage
	deadline, nextDiscover, recoverUntil time.Time
	config                               *p.GameConfig
	buffered                             *p.GameMessage
}
type handoff struct {
	result       string
	deadline     time.Time
	seq          int64
	transferring bool
}
type node struct {
	in                               chan packet
	unicast, multicast               *reader
	interfaces                       []multicastInterface
	server                           netip.AddrPort
	catalog                          map[gameKey]listing
	nextPoll, nextAnnounce, nextTick time.Time
	now                              time.Time
	key                              gameKey
	g                                *game
	self, leader                     int32
	seq                              int64
	links                            map[netip.AddrPort]*link
	windows                          map[netip.AddrPort]*replyWindow
	outgoing                         map[int64]*pending
	joining                          *joining
	leaving                          *handoff
	roleHint                         p.NodeRole
	roleOrder                        int32
	switching                        bool
	message                          string
	quit                             bool
}

func newNode() (*node, error) {
	n := &node{in: make(chan packet, 128), catalog: make(map[gameKey]listing), interfaces: multicastInterfaces(), now: time.Now()}
	if err := n.socket(); err != nil {
		return nil, err
	}
	if conn, err := openMulticast(n.interfaces); err == nil {
		n.multicast = receive(conn, n.in, true)
	}
	return n, nil
}
func (n *node) socket() error {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return err
	}
	n.unicast.close()
	n.unicast = receive(conn, n.in, false)
	return nil
}
func (n *node) reset(message string) {
	wasActive := n.key.name != ""
	n.key = gameKey{}
	n.g = nil
	n.self, n.leader, n.seq = 0, 0, 0
	n.links = make(map[netip.AddrPort]*link)
	n.windows = make(map[netip.AddrPort]*replyWindow)
	n.outgoing = make(map[int64]*pending)
	n.joining, n.leaving = nil, nil
	n.roleHint, n.roleOrder = normal, -1
	n.switching = false
	n.message = message
	x5Food = false
	clear(extraGrow)
	if wasActive {
		if err := n.socket(); err != nil {
			n.message = err.Error()
			n.quit = true
		}
	}
}
func (n *node) envelope() *p.GameMessage {
	if n.seq == math.MaxInt64 {
		n.reset("Исчерпан счётчик сообщений")
		return nil
	}
	n.seq++
	m := &p.GameMessage{MsgSeq: proto.Int64(n.seq), ProtocolVersion: proto.Uint32(2)}
	if n.key.name != "" {
		m.GameName = proto.String(n.key.name)
	}
	if n.self != 0 {
		m.SenderId = proto.Int32(n.self)
	}
	return m
}
func (n *node) wire(addr netip.AddrPort, m *p.GameMessage) {
	if !addr.IsValid() || m == nil {
		return
	}
	data, err := proto.Marshal(m)
	if err != nil || len(data) > maxPacket {
		n.reset("Ошибка кодирования UDP-сообщения или превышен лимит 1200 байт")
		return
	}
	n.unicast.conn.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
	if addr == group {
		raw, err := n.unicast.conn.SyscallConn()
		if err != nil {
			return
		}
		for _, it := range n.interfaces {
			var setErr error
			raw.Control(func(fd uintptr) {
				req := syscall.IPMreqn{Address: it.address, Ifindex: it.index}
				setErr = syscall.SetsockoptIPMreqn(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, &req)
			})
			if setErr == nil {
				n.unicast.conn.WriteToUDPAddrPort(data, addr)
			}
		}
		return
	}
	n.unicast.conn.WriteToUDPAddrPort(data, addr)
	if peer := n.links[addr]; peer != nil {
		peer.sent = n.now
	}
}
func (n *node) track(addr netip.AddrPort, m *p.GameMessage) bool {
	if m == nil || !addr.IsValid() {
		return false
	}
	count := 0
	for seq, item := range n.outgoing {
		if item.addr != addr {
			continue
		}
		old := item.msg
		replace := (m.GetState() != nil && old.GetState() != nil && n.leaving == nil) ||
			(m.GetSteer() != nil && old.GetSteer() != nil) || (m.GetPing() != nil && old.GetPing() != nil) ||
			(m.GetNodeRoleChange() != nil && old.GetNodeRoleChange() != nil && n.leaving == nil)
		if replace || m.GetMsgSeq()-seq >= windowSize {
			delete(n.outgoing, seq)
		} else {
			count++
		}
	}

	if count >= 64 || (count >= 60 && (m.GetPing() != nil || m.GetSteer() != nil || m.GetState() != nil) && n.leaving == nil) {
		return false
	}
	n.outgoing[m.GetMsgSeq()] = &pending{addr, m, n.now}
	n.wire(addr, m)
	return true
}
func (n *node) touch(addr netip.AddrPort) *link {
	peer := n.links[addr]
	if peer == nil {
		peer = &link{steer: -1, status: -1}
		n.links[addr] = peer
	}
	peer.seen = n.now
	return peer
}
func (n *node) ack(in *p.GameMessage, self int32) *p.GameMessage {
	m := &p.GameMessage{MsgSeq: in.MsgSeq, ProtocolVersion: proto.Uint32(2), GameName: in.GameName,
		ReceiverId: in.SenderId, Type: &p.GameMessage_Ack{Ack: &p.GameMessage_AckMsg{}}}
	if self > 0 {
		m.SenderId = proto.Int32(self)
	}
	return m
}
func (n *node) reject(addr netip.AddrPort, in *p.GameMessage, reason string) *p.GameMessage {
	m := n.envelope()
	if m == nil {
		return nil
	}
	m.ReceiverId = in.SenderId
	m.Type = &p.GameMessage_Error{Error: &p.GameMessage_ErrorMsg{RequestSeq: in.MsgSeq, ErrorMessage: proto.String(reason)}}
	if !n.track(addr, m) {
		return nil
	}
	return m
}
func (n *node) discover(addr netip.AddrPort) {
	if !addr.IsValid() {
		return
	}
	m := n.envelope()
	if m == nil {
		return
	}
	m.GameName, m.SenderId = nil, nil
	m.Type = &p.GameMessage_Discover{Discover: &p.GameMessage_DiscoverMsg{}}
	n.wire(addr, m)
}
func (n *node) isMaster() bool { return n.g != nil && n.self != 0 && n.self == n.leader }
func (n *node) announce(addr netip.AddrPort) {
	if !n.isMaster() {
		return
	}
	_, space := n.g.spawn(0, false)
	m := n.envelope()
	if m == nil {
		return
	}
	m.GameName, m.SenderId = nil, nil
	m.Type = &p.GameMessage_Announcement{Announcement: &p.GameMessage_AnnouncementMsg{Games: []*p.GameAnnouncement{{
		GameName: proto.String(n.key.name), Config: n.g.config, Players: n.g.wirePlayers(n.self),
		CanJoin: proto.Bool(space && len(n.g.players) < 6 && n.g.next < math.MaxInt32 && len(n.windows) < maxEndpoints),
	}}}}
	n.wire(addr, m)
}
func (n *node) games() []listing {
	list := make([]listing, 0, len(n.catalog))
	for _, v := range n.catalog {
		list = append(list, v)
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].key, list[j].key
		if a.name == b.name {
			return a.addr.Compare(b.addr) < 0
		}
		return a.name < b.name
	})
	return list
}
func (n *node) announcements(x packet, m *p.GameMessage) {
	if !x.multicast && x.from != n.server && x.from != n.key.addr {
		return
	}
	for _, a := range m.GetAnnouncement().Games {
		if !validName(a.GetGameName(), 32) || !validConfig(a.Config) {
			continue
		}
		var id int32
		for _, pl := range a.Players.GetPlayers() {
			if pl.GetRole() == master {
				id = pl.GetId()
			}
		}
		if _, ok := readPlayers(a.Players, id, x.from); !ok {
			continue
		}
		key := gameKey{a.GetGameName(), x.from}
		old, exists := n.catalog[key]
		if exists || len(n.catalog) < 512 {
			n.catalog[key] = listing{key, a, n.now, old.lan || x.multicast, old.internet || x.from == n.server}
		}
		if n.joining != nil && key == n.key && n.joining.config == nil {
			n.joining.config = a.Config
			n.completeJoin()
		}
	}
}
func (n *node) create(name, player string, config *p.GameConfig) {
	if !validName(name, 32) || !validName(player, 24) || !validConfig(config) {
		n.message = "Проверьте имена и параметры поля"
		return
	}
	n.reset("")
	n.g = &game{config: config, next: 1, foods: make(map[cell]bool), turns: make(map[int32]p.Direction)}
	n.g.add(player, netip.AddrPort{}, playing, p.PlayerType_HUMAN, master)
	n.self, n.leader = 1, 1
	cheatID = n.self
	n.key.name = name
	n.nextTick = n.now.Add(n.interval())
	n.nextAnnounce = n.now
}
func (n *node) join(key gameKey, name string, status p.PlayerStatus, c *p.GameConfig) {
	if !key.addr.IsValid() || !validName(key.name, 32) || !validName(name, 24) {
		n.message = "Проверьте имена и доступность сервера"
		return
	}
	n.reset("Подключение…")
	n.key = key
	m := n.envelope()
	m.Type = &p.GameMessage_Join{Join: &p.GameMessage_JoinMsg{
		PlayerName: proto.String(name), GameName: proto.String(key.name), RequestedStatus: status.Enum(),
	}}
	n.joining = &joining{request: m, deadline: n.now.Add(5 * time.Second), config: c}
	n.track(key.addr, m)
}
func (n *node) completeJoin() {
	j := n.joining
	if j == nil || n.self == 0 || j.config == nil || j.buffered == nil {
		return
	}
	m := j.buffered
	if m.GetReceiverId() != n.self || m.GetSenderId() != n.leader {
		j.buffered = nil
		return
	}
	if g := decode(j.config, m.GetState().State, n.leader, n.key.addr); g != nil && g.player(n.self) != nil {
		n.g = g
		n.joining = nil
		n.message = ""
	}
}
func (n *node) interval() time.Duration {
	return time.Duration(n.g.config.GetStateDelayMs()) * time.Millisecond
}
func (n *node) publish(changed bool) {
	if changed {
		if n.g.order == math.MaxInt32 {
			n.reset("Исчерпан счётчик состояний")
			return
		}
		n.g.order++
	}
	state := n.g.snapshot(n.self)
	for _, pl := range n.g.players {
		if pl.GetId() != n.self {
			n.sendState(pl, state)
		}
	}
}
func (n *node) sendState(pl *p.GamePlayer, state *p.GameState) int64 {
	m := n.envelope()
	if m == nil {
		return 0
	}
	m.ReceiverId = pl.Id
	m.Type = &p.GameMessage_State{State: &p.GameMessage_StateMsg{State: state}}
	if !n.track(endpoint(pl), m) {
		return 0
	}
	return m.GetMsgSeq()
}
func (n *node) notify(pl *p.GamePlayer, sender, receiver *p.NodeRole, order int32) int64 {
	m := n.envelope()
	if m == nil {
		return 0
	}
	m.ReceiverId = pl.Id
	m.Type = &p.GameMessage_NodeRoleChange{NodeRoleChange: &p.GameMessage_NodeRoleChangeMsg{SenderRole: sender, ReceiverRole: receiver, StateOrder: proto.Int32(order)}}
	if !n.track(endpoint(pl), m) {
		return 0
	}
	return m.GetMsgSeq()
}
func (n *node) assignDeputy() *p.GamePlayer {
	if n.g.role(deputy) != nil {
		return nil
	}
	for _, pl := range n.g.players {
		if pl.GetRole() == normal {
			pl.Role = deputy.Enum()
			return pl
		}
	}
	return nil
}
func (n *node) updateRoster() {
	pl := n.assignDeputy()
	n.publish(true)
	if pl != nil && n.g != nil {
		n.notify(pl, nil, deputy.Enum(), n.g.order)
	}
	n.nextAnnounce = n.now
}

func (n *node) input(x packet) {
	if !x.from.Addr().Is4() || x.from.Port() == 0 || (!x.multicast && x.socket != n.unicast.conn) {
		return
	}
	m := &p.GameMessage{}
	if (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(x.data, m) != nil || m.GetProtocolVersion() != 2 || m.GetMsgSeq() < 0 || m.Type == nil {
		return
	}
	if m.GetAnnouncement() != nil {
		n.announcements(x, m)
		return
	}
	if x.multicast {
		return
	}
	if m.GetDiscover() != nil {
		n.announce(x.from)
		return
	}
	if n.key.name == "" || m.GetGameName() != n.key.name {
		return
	}
	if m.GetAck() != nil {
		n.onAck(x.from, m)
		return
	}

	window := n.windows[x.from]
	seq := m.GetMsgSeq()
	if window != nil {
		if seq <= window.high-windowSize {
			return
		}
		if reply, ok := window.replies[seq]; ok {
			if reply.request != fingerprint(m) || (!n.isMaster() && x.from != n.key.addr) || (n.isMaster() && (m.GetState() != nil || m.GetNodeRoleChange() != nil || m.GetError() != nil)) {
				return
			}
			if peer := n.links[x.from]; peer != nil {
				id := m.GetSenderId()
				if m.GetJoin() != nil {
					id = reply.response.GetReceiverId()
				}
				if !n.isMaster() || (id > 0 && endpoint(n.g.player(id)) == x.from) {
					peer.seen = n.now
				}
			}
			n.wire(x.from, reply.response)
			return
		}
	}
	if j := m.GetJoin(); j != nil {
		if !n.isMaster() || n.leaving != nil || m.SenderId != nil || (m.ReceiverId != nil && m.GetReceiverId() != n.self) ||
			j.GetGameName() != n.key.name || !validName(j.GetPlayerName(), 24) || !validType(j.GetPlayerType()) || !validStatus(j.GetRequestedStatus()) {
			return
		}
		if window == nil && len(n.windows) >= maxEndpoints {
			return
		}
		for _, pl := range n.g.players {
			if endpoint(pl) == x.from && pl.GetId() != n.self {
				n.touch(x.from)
				ack := n.ack(m, n.self)
				ack.ReceiverId = pl.Id
				n.remember(x.from, m, ack)
				n.wire(x.from, ack)
				n.sendState(pl, n.g.snapshot(n.self))
				return
			}
		}
		pl := n.g.add(j.GetPlayerName(), x.from, j.GetRequestedStatus(), j.GetPlayerType(), normal)
		if pl == nil {
			if n.pendingErrors(x.from) >= 8 {
				return
			}
			n.remember(x.from, m, n.reject(x.from, m, "Нет места для подключения"))
			if w := n.windows[x.from]; w != nil {
				w.until = n.now.Add(silence)
			}
			return
		}
		n.touch(x.from)
		ack := n.ack(m, n.self)
		ack.ReceiverId = pl.Id
		n.remember(x.from, m, ack)
		n.wire(x.from, ack)
		n.updateRoster()
		return
	}
	if n.isMaster() {
		n.fromPlayer(x.from, m)
		return
	}
	n.fromLeader(x.from, m)
}

func (n *node) pendingErrors(addr netip.AddrPort) int {
	count := 0
	for _, item := range n.outgoing {
		if item.addr == addr && item.msg.GetError() != nil {
			count++
		}
	}
	return count
}

func (n *node) remember(addr netip.AddrPort, in, reply *p.GameMessage) {
	if reply == nil {
		return
	}
	w := n.windows[addr]
	if w == nil {
		if len(n.windows) >= maxEndpoints {
			return
		}
		w = &replyWindow{high: -1, replies: make(map[int64]cachedReply)}
		n.windows[addr] = w
	}
	w.remember(in, reply)
}

func (n *node) confirm(addr netip.AddrPort, m *p.GameMessage, self int32) {
	ack := n.ack(m, self)
	n.remember(addr, m, ack)
	n.wire(addr, ack)
}

func (n *node) onAck(from netip.AddrPort, m *p.GameMessage) {
	seq := m.GetMsgSeq()
	item := n.outgoing[seq]
	if item == nil || item.addr != from {
		return
	}
	sent := item.msg
	if sent.GetJoin() != nil {
		j := n.joining
		if j == nil || !j.recoverUntil.IsZero() || !n.now.Before(j.deadline) || m.GetSenderId() <= 0 || m.GetReceiverId() <= 0 || m.GetSenderId() == m.GetReceiverId() {
			return
		}
		if j.buffered != nil && (j.buffered.GetReceiverId() != m.GetReceiverId() || j.buffered.GetSenderId() != m.GetSenderId()) {
			return
		}
		n.self, n.leader = m.GetReceiverId(), m.GetSenderId()
		n.touch(from)
		delete(n.outgoing, seq)
		n.completeJoin()
		return
	}
	if m.GetSenderId() != sent.GetReceiverId() || m.GetReceiverId() != sent.GetSenderId() {
		return
	}
	if peer := n.links[from]; peer != nil {
		peer.seen = n.now
	}
	delete(n.outgoing, seq)
	if n.leaving == nil || seq != n.leaving.seq {
		return
	}
	if !n.isMaster() || n.leaving.transferring {
		n.reset(n.leaving.result)
		return
	}
	pl := n.g.role(deputy)
	if pl == nil || endpoint(pl) != from || n.g.order == math.MaxInt32 {
		n.reset("")
		return
	}
	n.leaving.transferring = true
	n.leaving.seq = n.notify(pl, normal.Enum(), master.Enum(), n.g.order+1)
}

func (n *node) fromPlayer(from netip.AddrPort, m *p.GameMessage) {
	id := m.GetSenderId()
	pl := n.g.player(id)
	if pl == nil || id == n.self || endpoint(pl) != from || m.GetReceiverId() != n.self {
		return
	}
	if m.GetSteer() == nil && m.GetPlayerStatusChange() == nil && m.GetLeave() == nil && m.GetPing() == nil {
		return
	}
	if m.GetSteer() != nil && !validDir(m.GetSteer().GetDirection()) {
		return
	}
	if m.GetPlayerStatusChange() != nil && !validStatus(m.GetPlayerStatusChange().GetStatus()) {
		return
	}
	peer := n.touch(from)
	seq := m.GetMsgSeq()
	if n.leaving != nil && m.GetPing() == nil {
		return
	}
	switch {
	case m.GetSteer() != nil:
		if pl.GetStatus() == playing && seq > peer.steer {
			if n.g.steer(id, m.GetSteer().GetDirection()) {
				peer.steer = seq
			}
		}
	case m.GetPlayerStatusChange() != nil:
		if seq > peer.status {
			desired := m.GetPlayerStatusChange().GetStatus()
			if desired == playing && pl.GetStatus() == viewing && n.pendingErrors(from) >= 8 {
				return
			}
			peer.status = seq
			changed, ok := n.g.status(id, desired)
			if !ok {
				n.remember(from, m, n.reject(from, m, "Нет места для новой змейки"))
				return
			}
			n.confirm(from, m, n.self)
			if changed {
				n.publish(true)
			} else {
				n.sendState(pl, n.g.snapshot(n.self))
			}
			return
		}
	case m.GetLeave() != nil:
		n.confirm(from, m, n.self)
		n.drop(from, id)
		n.updateRoster()
		return
	}
	n.confirm(from, m, n.self)
}

func (n *node) drop(addr netip.AddrPort, id int32) {
	delete(n.links, addr)
	delete(n.windows, addr)
	for seq, item := range n.outgoing {
		if item.addr == addr {
			delete(n.outgoing, seq)
		}
	}
	n.g.remove(id)
}

func (n *node) fromLeader(from netip.AddrPort, m *p.GameMessage) {
	change := m.GetNodeRoleChange()
	if change != nil {
		valid := func(role *p.NodeRole) bool {
			return role == nil || *role == normal || *role == deputy || *role == master
		}
		if (change.SenderRole == nil && change.ReceiverRole == nil) || !valid(change.SenderRole) || !valid(change.ReceiverRole) || change.GetStateOrder() < 0 {
			return
		}
	}
	if from != n.key.addr {
		if n.g == nil {
			return
		}
		d := n.g.role(deputy)
		if d == nil || d.GetId() == n.self || endpoint(d) != from || d.GetId() != m.GetSenderId() || m.GetReceiverId() != n.self {
			return
		}
		if change == nil || change.GetSenderRole() != master || change.GetReceiverRole() == master {
			return
		}
		if change.GetStateOrder() <= n.g.order {
			n.confirm(from, m, n.self)
			return
		}
		n.follow(d)
	}
	if n.self == 0 {
		n.beforeAck(from, m)
		return
	}
	if m.GetSenderId() != n.leader || m.GetReceiverId() != n.self {
		return
	}
	switch {
	case m.GetError() != nil:
		n.onError(from, m)
	case m.GetState() != nil:
		state := m.GetState().State
		var config *p.GameConfig
		if n.g != nil {
			config = n.g.config
		} else if n.joining != nil {
			config = n.joining.config
		}
		if config != nil {
			g := decode(config, state, n.leader, from)
			if g == nil || g.player(n.self) == nil {
				return
			}
			n.touch(from)
			n.confirm(from, m, n.self)
			if n.g == nil || g.order > n.g.order {
				n.g = g
				n.switching = false
				n.joining = nil
				if n.roleOrder <= g.order {
					n.roleOrder = -1
				}
				if n.message == "Подключение…" {
					n.message = ""
				}
			}
		} else if n.joining != nil && n.validEarlyState(m, from) {
			n.touch(from)
			n.confirm(from, m, n.self)
			n.buffer(m)
		}
	case m.GetPing() != nil:
		n.touch(from)
		n.confirm(from, m, n.self)
	case change != nil:
		n.touch(from)
		n.confirm(from, m, n.self)
		if n.g == nil {
			return
		}
		if change.GetReceiverRole() == master && change.GetSenderRole() == normal &&
			n.localRole() == deputy && change.GetStateOrder() > n.g.order {
			n.promote(change.GetStateOrder())
			return
		}
		if change.GetStateOrder() > n.g.order && change.GetStateOrder() >= n.roleOrder &&
			change.ReceiverRole != nil && change.GetReceiverRole() != master {
			n.roleOrder, n.roleHint = change.GetStateOrder(), change.GetReceiverRole()
		}
	}
}

func (n *node) validEarlyState(m *p.GameMessage, from netip.AddrPort) bool {
	state := m.GetState().State
	players, ok := readPlayers(state.Players, m.GetSenderId(), from)
	if !ok || state.GetStateOrder() < 0 || m.GetSenderId() == m.GetReceiverId() || m.GetReceiverId() <= 0 {
		return false
	}
	for _, pl := range players {
		if pl.GetId() == m.GetReceiverId() {
			if n.self != 0 {
				return n.self == pl.GetId()
			}
			addr := endpoint(pl)
			if int(addr.Port()) != n.unicast.conn.LocalAddr().(*net.UDPAddr).Port {
				return false
			}
			addresses, _ := net.InterfaceAddrs()
			for _, local := range addresses {
				prefix, err := netip.ParsePrefix(local.String())
				if err == nil && prefix.Addr() == addr.Addr() {
					return true
				}
			}
			return addr.Addr().IsLoopback() && from.Addr().IsLoopback()
		}
	}
	return false
}

func (n *node) buffer(m *p.GameMessage) {
	j := n.joining
	if old := j.buffered; old == nil || m.GetState().State.GetStateOrder() > old.GetState().State.GetStateOrder() {
		j.buffered = m
	}
}

func (n *node) beforeAck(from netip.AddrPort, m *p.GameMessage) {
	j := n.joining
	if j == nil || !j.recoverUntil.IsZero() {
		return
	}
	switch {
	case m.GetError() != nil && m.GetSenderId() > 0:
		n.onError(from, m)
	case m.GetState() != nil && n.validEarlyState(m, from):
		if j.config != nil && decode(j.config, m.GetState().State, m.GetSenderId(), from) == nil {
			return
		}
		n.confirm(from, m, m.GetReceiverId())
		n.buffer(m)
	case m.GetPing() != nil && j.buffered != nil && m.GetSenderId() == j.buffered.GetSenderId() && m.GetReceiverId() == j.buffered.GetReceiverId():
		n.confirm(from, m, m.GetReceiverId())
	}
}

func (n *node) onError(from netip.AddrPort, m *p.GameMessage) {
	e := m.GetError()
	if !validName(e.GetErrorMessage(), 128) || e.GetRequestSeq() < 0 {
		return
	}
	request := n.outgoing[e.GetRequestSeq()]
	if request == nil || request.addr != from || (request.msg.GetJoin() == nil && request.msg.GetPlayerStatusChange() == nil) {
		return
	}
	n.confirm(from, m, n.self)
	delete(n.outgoing, e.GetRequestSeq())
	if request.msg.GetJoin() != nil {
		n.joining = nil
		n.message = e.GetErrorMessage()
		return
	}
	n.touch(from)
	n.message = e.GetErrorMessage()
}

func (n *node) localRole() p.NodeRole {
	if n.roleOrder >= 0 {
		return n.roleHint
	}
	return n.g.player(n.self).GetRole()
}

func (n *node) follow(pl *p.GamePlayer) {
	old := n.key.addr
	n.leader = pl.GetId()
	n.key.addr = endpoint(pl)
	n.switching = true
	n.roleOrder = -1
	delete(n.links, old)
	n.touch(n.key.addr)
	for seq, item := range n.outgoing {
		if item.addr != old {
			continue
		}
		if item.msg.GetPing() != nil {
			delete(n.outgoing, seq)
			continue
		}
		item.addr = n.key.addr
		item.msg.ReceiverId = pl.Id
		n.wire(item.addr, item.msg)
		item.sent = n.now
	}
}

func (n *node) promote(order int32) {
	g := n.g
	previous := n.leader
	n.leader = n.self
	cheatID = n.self
	n.key.addr = netip.AddrPort{}
	n.roleOrder = -1
	n.switching = false
	n.leaving = nil
	n.links = make(map[netip.AddrPort]*link)
	n.outgoing = make(map[int64]*pending)
	g.player(n.self).Role = master.Enum()
	g.remove(previous)
	for _, pl := range g.players {
		if pl.GetId() != n.self && pl.GetRole() == deputy {
			pl.Role = normal.Enum()
		}
	}
	d := n.assignDeputy()
	if order <= g.order {
		if g.order == math.MaxInt32 {
			n.reset("Исчерпан счётчик состояний")
			return
		}
		order = g.order + 1
	}
	g.order = order
	n.nextTick = n.now.Add(n.interval())
	n.nextAnnounce = n.now
	for _, pl := range g.players {
		if pl.GetId() == n.self {
			continue
		}
		n.touch(endpoint(pl))
		var role *p.NodeRole
		if pl == d {
			role = deputy.Enum()
		}
		n.notify(pl, master.Enum(), role, g.order)
	}
	if n.g != nil {
		n.publish(false)
	}
}

func (n *node) sendLeader(m *p.GameMessage) bool {
	if m == nil {
		return false
	}
	m.ReceiverId = proto.Int32(n.leader)
	return n.track(n.key.addr, m)
}

func (n *node) steer(d p.Direction) {
	if n.g == nil || n.leaving != nil || n.g.player(n.self).GetStatus() != playing {
		return
	}
	if n.isMaster() {
		n.g.steer(n.self, d)
		return
	}
	m := n.envelope()
	if m == nil {
		return
	}
	m.Type = &p.GameMessage_Steer{Steer: &p.GameMessage_SteerMsg{Direction: d.Enum()}}
	n.sendLeader(m)
}

func (n *node) toggle() {
	if n.g == nil || n.leaving != nil {
		return
	}
	desired := playing
	if n.g.player(n.self).GetStatus() == playing {
		desired = viewing
	}
	n.message = ""
	if n.isMaster() {
		changed, ok := n.g.status(n.self, desired)
		if changed {
			n.publish(true)
		}
		if !ok {
			n.message = "Нет места для новой змейки"
		}
		return
	}
	for _, item := range n.outgoing {
		if item.msg.GetPlayerStatusChange() != nil {
			return
		}
	}
	m := n.envelope()
	if m == nil {
		return
	}
	m.Type = &p.GameMessage_PlayerStatusChange{PlayerStatusChange: &p.GameMessage_PlayerStatusChangeMsg{Status: desired.Enum()}}
	if !n.sendLeader(m) {
		n.message = "Очередь заполнена. Повторите смену статуса"
	}
}

func (n *node) leave() {
	if n.leaving != nil {
		return
	}
	if n.self == 0 || (n.isMaster() && n.g.role(deputy) == nil) {
		n.reset("")
		return
	}
	n.leaving = &handoff{deadline: n.now.Add(silence)}
	n.message = "Выход из игры…"
	if n.isMaster() {
		n.leaving.seq = n.sendState(n.g.role(deputy), n.g.snapshot(n.self))
		return
	}
	m := n.envelope()
	if m == nil {
		return
	}
	m.Type = &p.GameMessage_Leave{Leave: &p.GameMessage_LeaveMsg{}}
	if n.sendLeader(m) {
		n.leaving.seq = m.GetMsgSeq()
	}
}

func (n *node) timers(now time.Time) {
	n.now = now
	for key, v := range n.catalog {
		if now.Sub(v.seen) >= expiry {
			delete(n.catalog, key)
		}
	}
	if n.key.name == "" {
		if !now.Before(n.nextPoll) {
			n.discover(n.server)
			n.nextPoll = now.Add(time.Second)
		}
		return
	}
	if n.leaving != nil && !now.Before(n.leaving.deadline) {
		n.reset(n.leaving.result)
		return
	}
	if j := n.joining; j != nil {
		if !j.recoverUntil.IsZero() {
			if !now.Before(j.recoverUntil) {
				n.reset("Игра не найдена после потери ведущего")
				return
			}
			for _, entry := range n.games() {
				if entry.key.name != n.key.name || entry.key == n.key || entry.seen.Before(j.recoverUntil.Add(-expiry)) {
					continue
				}
				n.key = entry.key
				j.config, j.buffered = entry.info.Config, nil
				j.deadline, j.recoverUntil = now.Add(5*time.Second), time.Time{}
				n.message = "Подключение…"
				n.track(n.key.addr, j.request)
				break
			}
			if !now.Before(n.nextPoll) {
				n.discover(n.server)
				n.nextPoll = now.Add(time.Second)
			}
		} else if !now.Before(j.deadline) {
			if n.self != 0 {
				n.leave()
				if n.leaving != nil {
					n.leaving.result = "Не получены параметры или состояние игры"
				}
				return
			}
			n.reset("Ведущий не подтвердил подключение за 5 секунд")
			return
		} else if n.self != 0 && j.config == nil && !now.Before(j.nextDiscover) {
			n.discover(n.key.addr)
			j.nextDiscover = now.Add(500 * time.Millisecond)
		}
	} else if n.g == nil {
		return
	}
	if n.isMaster() && n.leaving == nil {
		changed := false
		for addr, peer := range n.links {
			if now.Sub(peer.seen) < silence {
				continue
			}
			for _, pl := range n.g.players {
				if pl.GetId() != n.self && endpoint(pl) == addr {
					n.drop(addr, pl.GetId())
					changed = true
					break
				}
			}
		}
		if changed {
			n.updateRoster()
		}
		if !n.isMaster() {
			return
		}
		if !now.Before(n.nextTick) {
			n.g.tick()
			n.nextTick = n.nextTick.Add(n.interval())
			if !n.nextTick.After(now) {
				n.nextTick = now.Add(n.interval())
			}
			n.publish(true)
		}
		if !now.Before(n.nextAnnounce) {
			n.announce(group)
			n.nextAnnounce = now.Add(time.Second)
		}
	} else if !n.isMaster() && n.self != 0 && n.leaving == nil {
		if peer := n.links[n.key.addr]; peer != nil && now.Sub(peer.seen) >= silence {
			switch {
			case n.joining != nil:
				n.self, n.leader = 0, 0
				delete(n.links, n.key.addr)
				clear(n.outgoing)
				n.joining.buffered = nil
				n.joining.nextDiscover = time.Time{}
				n.joining.recoverUntil = now.Add(expiry)
				n.nextPoll = now
				n.message = "Связь с ведущим потеряна. Поиск нового ведущего…"
			case n.g == nil:
				n.reset("Связь с ведущим потеряна")
			case !n.switching && n.localRole() == deputy:
				n.promote(0)
			case !n.switching && n.g.role(deputy) != nil && n.g.role(deputy).GetId() != n.self:
				n.follow(n.g.role(deputy))
			default:
				n.reset("Ведущий и доступный заместитель отсутствуют")
			}
		}
	}
	for seq, item := range n.outgoing {
		if item.msg.GetError() != nil && n.links[item.addr] == nil {
			window := n.windows[item.addr]
			if window == nil {
				delete(n.outgoing, seq)
				continue
			}
			if window.until.IsZero() {
				window.until = now.Add(silence)
			}
			if !now.Before(window.until) {
				delete(n.outgoing, seq)
				continue
			}
		}
		if now.Sub(item.sent) >= retry {
			n.wire(item.addr, item.msg)
			item.sent = now
		}
	}
	for addr, peer := range n.links {
		if now.Sub(peer.sent) < retry {
			continue
		}
		id := n.leader
		if n.isMaster() {
			id = 0
			for _, pl := range n.g.players {
				if endpoint(pl) == addr {
					id = pl.GetId()
					break
				}
			}
		}
		if id == 0 {
			continue
		}
		m := n.envelope()
		if m == nil {
			return
		}
		m.ReceiverId = proto.Int32(id)
		m.Type = &p.GameMessage_Ping{Ping: &p.GameMessage_PingMsg{}}
		n.track(addr, m)
	}
}

func resolveServer(ctx context.Context) (netip.AddrPort, error) {
	resolver := net.Resolver{PreferGo: true}
	ips, err := resolver.LookupNetIP(ctx, "ip4", "snakes.ippolitov.me")
	if err != nil {
		return netip.AddrPort{}, err
	}
	if len(ips) == 0 {
		return netip.AddrPort{}, fmt.Errorf("IPv4-адрес сервера курса отсутствует")
	}
	return netip.AddrPortFrom(ips[0].Unmap(), 9193), nil
}