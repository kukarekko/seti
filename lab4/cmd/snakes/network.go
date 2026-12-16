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
	retry = 100 * time.Millisecond
	silence = time.Second
	expiry = 3 * time.Second
	maxPacket = 1200
	windowSize = 1024
	maxEndpoints = 128
)

var group = netip.MustParseAddrPort("239.192.0.4:9193")

//udp					
type packet struct {
	data []byte
	from netip.AddrPort
	socket *net.UDPConn
	multicast bool
}

type reader struct { //обертка над юдп осокетом с фоновой горутиной чтения и каналами 
	conn *net.UDPConn
	stop, done chan struct{}
}

//запускает фоновую горутину, которая
//  читает пакеты из conn и кладет их в канал aut 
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

//закрытие сокета и ожидание завершения фоновой горутины 
func (r *reader) close() {
	if r != nil {
		close(r.stop)
		r.conn.Close()
		<-r.done
	}
}

//сетевой интерфейс для мультикаста
type multicastInterface struct {
	index int32
	address [4]byte
}

// собирает все включенные IPv4 интерфейсы с поддержкой мультикаста
func multicastInterfaces() []multicastInterface {
	list, _ := net.Interfaces() //берем все сетевые интерфейсы системы 
	var result []multicastInterface
	for _, it := range list {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagMulticast == 0 {//выкл и без мультикаста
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

// открывает мультикаст сокет на 9193 с SO_REUSEADDR и подписывается на группу 239.192.0.4
func openMulticast(interfaces []multicastInterface) (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		err := raw.Control(func(fd uintptr) { //разрешаем переиспользование адреса\порта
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
	raw.Control(func(fd uintptr) { //подписываемся на мультикаст группу на каждом 
		for _, it := range interfaces {
			req := syscall.IPMreqn{Multiaddr: group.Addr().As4(), Address: it.address, Ifindex: it.index}
			syscall.SetsockoptIPMreqn(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &req)
		}
	})
	return udp, nil
}

//уник ключ игры (название + IP:port мастера)
type gameKey struct {
	name string
	addr netip.AddrPort
}

//запись об игре в списке лобби
type listing struct {
	key gameKey
	info *p.GameAnnouncement
	seen time.Time
	lan, internet bool
}

// окно кэшированных ответов от одного соседа (защита от дубликатов при потере Ack)
type replyWindow struct {
	high int64
	replies map[int64]cachedReply
	until time.Time
}

// хэш исходного запроса + готовый ответ на него
type cachedReply struct {
	request [32]byte
	response *p.GameMessage
}

// считает SHA-256 от protobuf пакета 
func fingerprint(m *p.GameMessage) [32]byte {
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	return sha256.Sum256(data)
}

//сохраняет ответ в окно дедупликации и сдвигает его пришел новый максимальный номер
func (w *replyWindow) remember(in, reply *p.GameMessage) {
	seq := in.GetMsgSeq()
	if seq > w.high {
		w.high = seq
		for number := range w.replies { //чистим старые записи за пределами окна
			if number <= seq-windowSize {
				delete(w.replies, number)
			}
		}
	}
	w.replies[seq] = cachedReply{fingerprint(in), reply} //сохр хэш запрос и ответ на него
}

//сост связи с конкретным соседом
type link struct {
	seen, sent time.Time
	steer, status int64
}

//отправленное сообщение которое ждет ack
type pending struct {
	addr netip.AddrPort
	msg *p.GameMessage
	sent time.Time
}

//состояние процесса подключения к игре
type joining struct {
	request *p.GameMessage
	deadline, nextDiscover, recoverUntil time.Time
	config *p.GameConfig
	buffered *p.GameMessage
}

//состояние конкретного выхода из игры
type handoff struct {
	result string
	deadline time.Time
	seq int64
	transferring bool
}

// главный сетевой узел клиента/сервера (вся сеть и текущая сессия)
type node struct {
	in chan packet
	unicast, multicast *reader
	interfaces []multicastInterface
	server netip.AddrPort
	catalog map[gameKey]listing
	nextPoll, nextAnnounce, nextTick time.Time
	now time.Time
	key gameKey
	g *game
	self, leader int32
	seq int64
	links map[netip.AddrPort]*link
	windows map[netip.AddrPort]*replyWindow
	outgoing map[int64]*pending
	deferred []*pending
	joining *joining
	leaving *handoff
	roleHint p.NodeRole
	roleOrder int32
	switching bool
	message string
	quit bool
}

//создаст новый сетевой узел и поднимет юникаст и мультикаст сокеты
func newNode() (*node, error) {
	n := &node{in: make(chan packet, 128), catalog: make(map[gameKey]listing), interfaces: multicastInterfaces(), now: time.Now()}
	if err := n.socket(); err != nil { //открываем основной юникаст юдп-сокет на случ порту 
		return nil, err
	}
	if conn, err := openMulticast(n.interfaces); err == nil {
		n.multicast = receive(conn, n.in, true) // запускаем фоновую горутину чтения мультикаста в общий канал 
	}
	return n, nil
}

// переоткрывает unicast UDP-сокет на новом случайном порту  при сбросе сессии
func (n *node) socket() error {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return err
	}
	n.unicast.close()
	n.unicast = receive(conn, n.in, false)
	return nil
}

// сбрасывает текущую игровую сессию, очищает сетевые очереди и возвращает узел в лобби
func (n *node) reset(message string) {
	wasActive := n.key.name != "" //проверяем что мы в активной игре или впроуесса подключения 
	n.key = gameKey{}
	n.g = nil
	n.self, n.leader, n.seq = 0, 0, 0
	n.links = make(map[netip.AddrPort]*link) //чистим связи спакетами
	n.windows = make(map[netip.AddrPort]*replyWindow) //чистим кэш ответов
	n.outgoing = make(map[int64]*pending) //чистим очередь пакетов ждущих Ack
	n.deferred = nil
	n.joining, n.leaving = nil, nil
	n.roleHint, n.roleOrder = normal, -1
	n.switching = false
	n.message = message
	x5Food = false
	clear(extraGrow)
	if wasActive { //если вышли из сессии, меняем юдп порт, чтобы старые опоздавшие пакеты не мешали
		if err := n.socket(); err != nil {
			n.message = err.Error()
			n.quit = true
		}
	}
}

//созд заготовку исходного пакета GameMessage с новым mes_seq, версией протокола и общими полями сесссии
func (n *node) envelope() *p.GameMessage {
	if n.seq == math.MaxInt64 {
		n.reset("Исчерпан счётчик сообщений")
		return nil
	}
	n.seq++ //счет исход событий
	m := &p.GameMessage{MsgSeq: proto.Int64(n.seq), ProtocolVersion: proto.Uint32(2)}
	if n.key.name != "" { //если уже в игре или подкл - прикрепляем имя игры
		m.GameName = proto.String(n.key.name)
	}
	if n.self != 0 { // если уже получили свой id от мастера - указываем отправителя
		m.SenderId = proto.Int32(n.self)
	}
	return m
}

// сериализует protobuf-сообщение и отправляет его по UDP на указанный адрес
func (n *node) wire(addr netip.AddrPort, m *p.GameMessage) {
	if !addr.IsValid() || m == nil {
		return
	}
	data, err := proto.Marshal(m) //кодируем строку в байты
	if err != nil || len(data) > maxPacket {
		n.reset("Ошибка кодирования UDP-сообщения или превышен лимит 1200 байт")
		return
	}
	n.unicast.conn.SetWriteDeadline(time.Now().Add(20 * time.Millisecond)) //таймаут на запись, чтобы не завистнуть
	if addr == group {
		raw, err := n.unicast.conn.SyscallConn()
		if err != nil {
			return
		}
		for _, it := range n.interfaces { //отправлем пакет через каждый подходящий интерфейс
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
	n.unicast.conn.WriteToUDPAddrPort(data, addr) //юникаст отправка конкретному человеку
	if peer := n.links[addr]; peer != nil { //обнов время послед отправки этому соседу
		peer.sent = n.now
	}
}

//ставит пакет в очередь ожидания Ack и сразу отправляет его по сети
func (n *node) track(addr netip.AddrPort, m *p.GameMessage) bool {
	if m == nil || !addr.IsValid() {
		return false
	}
	count := 0 //сколько неподтвержденных пакетов уже в очереди для этого адреса
	for seq, item := range n.outgoing {
		if item.addr != addr {
			continue
		}
		old := item.msg
		replace := (m.GetState() != nil && old.GetState() != nil && n.leaving == nil) ||
			(m.GetSteer() != nil && old.GetSteer() != nil) || (m.GetPing() != nil && old.GetPing() != nil)
		//удаляем вытесненный пакет или тот, что выпал из окна дедупликации
		if replace {
			delete(n.outgoing, seq)
		} else if m.GetMsgSeq()-seq >= windowSize {
			delete(n.outgoing, seq)
			if old.GetPlayerStatusChange() != nil {
				n.message = "Результат смены статуса не определён"
			}
		} else {
			count++
		}
	}
	//защита от переполнения очереди, не более 64 пакетов на 1 получателя
	if count >= 64 || (count >= 60 && (m.GetPing() != nil || m.GetSteer() != nil || m.GetState() != nil) && n.leaving == nil) {
		return false
	}
	n.outgoing[m.GetMsgSeq()] = &pending{addr, m, n.now} // запоминаем для повторов каждые 100 мс до прихода Ack
	n.wire(addr, m) // отправляем первый раз прямо сейчас
	return true
}

// пытается отправить отложенные важные пакеты, если в очереди ожидания Ack освободилось место
func (n *node) flushDeferred() {
	if len(n.deferred) == 0 {
		return
	}
	rest := n.deferred[:0]
	for _, item := range n.deferred {
		if !n.track(item.addr, item.msg) {
			rest = append(rest, item)
		}
	}
	n.deferred = rest
}

//обновляет аремя последней активности соседа и сосд запись в links если ее там нет
func (n *node) touch(addr netip.AddrPort) *link {
	peer := n.links[addr]
	if peer == nil {
		peer = &link{steer: -1, status: -1}
		n.links[addr] = peer
	}
	peer.seen = n.now
	return peer
}

//формируем ответное сообщение AckMsg с тем же msg_seq что и у входящ пакета
func (n *node) ack(in *p.GameMessage, self int32) *p.GameMessage {
	m := &p.GameMessage{MsgSeq: in.MsgSeq, ProtocolVersion: proto.Uint32(2), GameName: in.GameName,
		ReceiverId: in.SenderId, Type: &p.GameMessage_Ack{Ack: &p.GameMessage_AckMsg{}}}
	if self > 0 {
		m.SenderId = proto.Int32(self)
	}
	return m
}

// формирует и отправляет сообщение об ошибке ErrorMsg в ответ на отклонённый запрос 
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

//отправляет запрос DiscoverMsg на указ адрес, чтобы узнать список доступных игр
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
	n.wire(addr, m) //шлем без ожидания Ack 
}

//проверка, евляется ли узел МАСТЕРОМ в тек игре
func (n *node) isMaster() bool { 
	return n.g != nil && n.self != 0 && n.self == n.leader 
}

//рассылает обьявление AnnouncementMsg о тек игре
func (n *node) announce(addr netip.AddrPort) {
	if !n.isMaster() { //анонсирует игру только мастер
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

// возвращает отсортированный список найденных игр для отображения в лобби
func (n *node) games() []listing {
	list := make([]listing, 0, len(n.catalog))
	for _, v := range n.catalog {
		list = append(list, v)
	}
	//сортируем по названию игры, а при совпадении - по IP:port сервера
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].key, list[j].key
		if a.name == b.name {
			return a.addr.Compare(b.addr) < 0
		}
		return a.name < b.name
	})
	return list
}

//обрабатывает входящий пакет AnnjuncementMsg (из мультикаста, от сервера курса или запросе конфига)
func (n *node) announcements(x packet, m *p.GameMessage) {
	if !x.multicast && x.from != n.server && x.from != n.key.addr { //принимаем анонсы только от мультикаста , от центрального сервера или мастрера 
		return
	}
	for _, a := range m.GetAnnouncement().Games {
		if !validName(a.GetGameName(), 32) || !validConfig(a.Config) { //проверяем валидность названия и гры и парам поля 
			continue
		}
		// ищем ID мастера в списке игроков, чтобы передать его в readPlayers для валидации
		var id int32
		for _, pl := range a.Players.GetPlayers() {
			if pl.GetRole() == master { 
				id = pl.GetId()
			}
		}
		//отбрасываем анонс если список игороков битый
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

//создает новую игру и делает текущий узел мастером 
func (n *node) create(name, player string, config *p.GameConfig) {
	if !validName(name, 32) || !validName(player, 24) || !validConfig(config) {
		n.message = "Проверьте имена и параметры поля"
		return
	}
	n.reset("") //сбрасываем прошлую сессию если была
	n.g = &game{config: config, next: 1, foods: make(map[cell]bool), turns: make(map[int32]p.Direction)}
	n.g.add(player, netip.AddrPort{}, playing, p.PlayerType_HUMAN, master)
	n.self, n.leader = 1, 1
	cheatID = n.self
	n.key.name = name
	n.nextTick = n.now.Add(n.interval()) //запускаем таймер первого игрового тика
	n.nextAnnounce = n.now //отправляем первый анонс игры в мультикаст
}

//начинает подключение к выбранной игре(отправляет JoinMsg и ставит таймер 5 мин)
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
	// запоминаем запрос в joining
	n.joining = &joining{request: m, deadline: n.now.Add(5 * time.Second), config: c}
	n.touch(key.addr)
	n.track(key.addr, m) // отправляем Join и ставим в очередь на повторы до прихода Ack
}

//завершает вход в игру, когда собраны id конфиг поля и первфй StateMsg
func (n *node) completeJoin() {
	j := n.joining
	if j == nil || n.self == 0 || j.config == nil || j.buffered == nil {
		return
	}
	m := j.buffered
	if m.GetReceiverId() != n.self || m.GetSenderId() != n.leader { //сверяем что буфферизированный State рил от лидера и адресован мне
		j.buffered = nil
		return
	}
	if g := decode(j.config, m.GetState().State, n.leader, n.key.addr); g != nil && g.player(n.self) != nil {
		n.g = g
		n.joining = nil
		n.message = ""
	}
}

//возвращает длительность одного игрового тика
func (n *node) interval() time.Duration {
	return time.Duration(n.g.config.GetStateDelayMs()) * time.Millisecond
}

// рассылает актуальное состояние игры (StateMsg) всем остальным игрокам
func (n *node) publish(changed bool) {
	if changed {
		if n.g.order == math.MaxInt32 {
			n.reset("Исчерпан счётчик состояний")
			return
		}
		n.g.order++
	}
	state := n.g.snapshot(n.self) //снимок поля
	for _, pl := range n.g.players {
		if pl.GetId() != n.self {
			n.sendState(pl, state)
		}
	}
}

//отправляет конкретному игроку пакет StateMsg и ставит его в очередь ожидания Ack
func (n *node) sendState(pl *p.GamePlayer, state *p.GameState) int64 {
	m := n.envelope() // создаём пакет с новым msg_seq
	if m == nil {
		return 0
	}
	m.ReceiverId = pl.Id
	m.Type = &p.GameMessage_State{State: &p.GameMessage_StateMsg{State: state}}
	if !n.track(endpoint(pl), m) { // ставим в outgoing и отправляем на IP:port игрока
		return 0
	}
	return m.GetMsgSeq() //возвр номер пакета
}

// отправляет игроку уведомление о смене роли (NodeRoleChangeMsg)
func (n *node) notify(pl *p.GamePlayer, sender, receiver *p.NodeRole, order int32) int64 {
	m := n.envelope()// создаём пакет с новым msg_seq
	if m == nil {
		return 0
	}
	addr := endpoint(pl)
	m.ReceiverId = pl.Id
	m.Type = &p.GameMessage_NodeRoleChange{NodeRoleChange: &p.GameMessage_NodeRoleChangeMsg{SenderRole: sender, ReceiverRole: receiver, StateOrder: proto.Int32(order)}}
	if !n.track(addr, m) { // ставим в очередь на подтверждение Ack
		n.deferred = append(n.deferred, &pending{addr, m, n.now})
	}
	return m.GetMsgSeq()
}

// назначает первого попавшегося обычного игрока заместителем, если его сейчас нет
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

// обновляет состав участников: назначает зама если нужно, рассылает новое состояние и шлет анонс в сеть
func (n *node) updateRoster() {
	pl := n.assignDeputy()
	n.publish(true)
	if pl != nil && n.g != nil {
		n.notify(pl, nil, deputy.Enum(), n.g.order)
	}
	n.nextAnnounce = n.now
}

// обработчик всех пришедших UDP-пакетов
func (n *node) input(x packet) {
	//проверка на валидный порт , что юникаст пришел на текущий сокет
	if !x.from.Addr().Is4() || x.from.Port() == 0 || (!x.multicast && x.socket != n.unicast.conn) {
		return
	}
	m := &p.GameMessage{}
	// декодируем protobuf и проверяем базовые поля
	if (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(x.data, m) != nil || m.GetProtocolVersion() != 2 || m.GetMsgSeq() < 0 || m.Type == nil {
		return
	}
	if m.GetAnnouncement() != nil {// анонс игры
		n.announcements(x, m)
		return
	}
	if x.multicast { // по мультикасту кроме анонсов ничего не принимаем
		return
	}
	if m.GetDiscover() != nil { // если кто-то ищет игры прямым запросом отвечаем анонсом (если мастер)
		n.announce(x.from)
		return
	}
	if n.key.name == "" || m.GetGameName() != n.key.name {
		return
	}
	if m.GetAck() != nil { // подтверждение доставки
		n.onAck(x.from, m)
		return
	}

	// проверяем окно дедупликации для этого отправителя
	window := n.windows[x.from]
	seq := m.GetMsgSeq()
	if window != nil {
		if seq <= window.high-windowSize { // слишком старый пакет за пределами окна - отбрасываем
			return
		}
		if reply, ok := window.replies[seq]; ok { // такой msg_seq уже видели раньше
			// убеждаемся по SHA-256 хэшу что это тот же самый пакет, и роль отправителя не нарушена
			if reply.request != fingerprint(m) || (!n.isMaster() && x.from != n.key.addr) || (n.isMaster() && (m.GetState() != nil || m.GetNodeRoleChange() != nil || m.GetError() != nil)) {
				return
			}
			// обновляем время активности соседа
			if peer := n.links[x.from]; peer != nil {
				id := m.GetSenderId()
				if m.GetJoin() != nil {
					id = reply.response.GetReceiverId() // у Join свой ID игрок узнает из нашего ответа Ack
				}
				if !n.isMaster() || (id > 0 && endpoint(n.g.player(id)) == x.from) {
					peer.seen = n.now
				}
			}
			n.wire(x.from, reply.response) // повторяем закэшированный ответ
			return
		}
	}

	// обработка запроса на вход в игру (JoinMsg)
	if j := m.GetJoin(); j != nil {
		if !n.isMaster() || n.leaving != nil || m.SenderId != nil || (m.ReceiverId != nil && m.GetReceiverId() != n.self) ||
			j.GetGameName() != n.key.name || !validName(j.GetPlayerName(), 24) || !validType(j.GetPlayerType()) || !validStatus(j.GetRequestedStatus()) {
			return
		}
		if window == nil && len(n.windows) >= maxEndpoints {
			return
		}
		// если с этого IP:port игрок уже подключён - возвращаем его текущий ID и State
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
		// пробуем добавить нового игрока в сессию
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
		//успешно добавили: шлём Ack с назначенным id, запоминаем в окне и рассылаем всем обновлённый состав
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

// считает сколько неподтверждённых сообщений ErrorMsg сейчас висит в очереди для этого адреса
func (n *node) pendingErrors(addr netip.AddrPort) int {
	count := 0
	for _, item := range n.outgoing {
		if item.addr == addr && item.msg.GetError() != nil {
			count++
		}
	}
	return count
}

// сохраняет пару "запрос -> ответ" в окно дедупликации для адреса addr
func (n *node) remember(addr netip.AddrPort, in, reply *p.GameMessage) {
	if reply == nil {
		return
	}
	w := n.windows[addr]
	if w == nil {
		if len(n.windows) >= maxEndpoints {
			return// сохраняет пару "входящий запрос -> наш ответ" в окно дедупликации для адреса addr 
		}
		w = &replyWindow{high: -1, replies: make(map[int64]cachedReply)}
		n.windows[addr] = w
	}
	w.remember(in, reply)
}

// собирает AckMsg на входящий пакет, запоминает его в окне дедупликации и отправляет обратно
func (n *node) confirm(addr netip.AddrPort, m *p.GameMessage, self int32) {
	ack := n.ack(m, self)
	n.remember(addr, m, ack)
	n.wire(addr, ack)
}

// обрабатывает входящее подтверждение AckMsg на наш ранее отправленный пакет
func (n *node) onAck(from netip.AddrPort, m *p.GameMessage) {
	seq := m.GetMsgSeq()
	item := n.outgoing[seq] // ищем отправленный пакет с таким же msg_seq
	if item == nil || item.addr != from {
		return
	}
	sent := item.msg
	// пришёл Ack на наш запрос подключения (JoinMsg)
	if sent.GetJoin() != nil {
		j := n.joining
		// проверяем, что мы всё ещё подключаемся
		if j == nil || !j.recoverUntil.IsZero() || !n.now.Before(j.deadline) || m.GetSenderId() <= 0 || m.GetReceiverId() <= 0 || m.GetSenderId() == m.GetReceiverId() {
			return
		}
		// если раньше уже успел прилететь StateMsg — сверяем, что ID в Ack и в State совпадают
		if j.buffered != nil && (j.buffered.GetReceiverId() != m.GetReceiverId() || j.buffered.GetSenderId() != m.GetSenderId()) {
			return
		}
		n.self, n.leader = m.GetReceiverId(), m.GetSenderId()
		n.touch(from)
		delete(n.outgoing, seq)
		n.flushDeferred()
		n.completeJoin()
		return
	}
	// для остальных пакетов проверяем совпадение ID
	if m.GetSenderId() != sent.GetReceiverId() || m.GetReceiverId() != sent.GetSenderId() {
		return
	}
	if peer := n.links[from]; peer != nil {
		peer.seen = n.now //сосед ответил - обновляем время активности
	}
	delete(n.outgoing, seq) // убираем подтверждённый пакет из очереди повторов
	n.flushDeferred()
	if n.leaving == nil || seq != n.leaving.seq { // если мы сейчас в процессе выхода из игры и подтвердился именно тот пакет, которого мы ждали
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

// обрабатывает входящие команды от обычных игроков, когда наш узел - мастер
func (n *node) fromPlayer(from netip.AddrPort, m *p.GameMessage) {
	id := m.GetSenderId()
	pl := n.g.player(id)
	// проверяем что игрок есть в списке, это не мы сами, его IP:port совпадает с отправителем и пакет адресован нам
	if pl == nil || id == n.self || endpoint(pl) != from || m.GetReceiverId() != n.self {
		return
	}
	// мастер принимает от игроков только поворот, смену статуса, выход или пинг
	if m.GetSteer() == nil && m.GetPlayerStatusChange() == nil && m.GetLeave() == nil && m.GetPing() == nil {
		return
	}
	if m.GetSteer() != nil && !validDir(m.GetSteer().GetDirection()) { //направление поворота
		return
	}
	if m.GetPlayerStatusChange() != nil && !validStatus(m.GetPlayerStatusChange().GetStatus()) { //целевой статус
		return
	}
	peer := n.touch(from) // обновляем время последней активности игрока
	seq := m.GetMsgSeq()
	if n.leaving != nil && m.GetPing() == nil { // если мастер сам сейчас выходит из игры - новые команды не принимаем
		return
	}
	switch {
	case m.GetSteer() != nil: //поворот змейки
	// применяем только если игрок жив и пакет новее предыдущего принятого поворота
		if pl.GetStatus() == playing && seq > peer.steer {
			if n.g.steer(id, m.GetSteer().GetDirection()) {
				peer.steer = seq
			}
		}
	case m.GetPlayerStatusChange() != nil: // запрос на смену статуса
		if seq > peer.status { //игноируем устаревшие пакеты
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
	case m.GetLeave() != nil: //игрок штатно выходит из игры
		n.confirm(from, m, n.self)
		n.drop(from, id)
		n.updateRoster()
		return
	}
	n.confirm(from, m, n.self)
}

// полностью удаляет игрока из сетевых структур
func (n *node) drop(addr netip.AddrPort, id int32) {
	delete(n.links, addr)
	for seq, item := range n.outgoing {
		if item.addr == addr {
			delete(n.outgoing, seq)
		}
	}
	n.g.remove(id)
}

// обрабатывает входящие пакеты от ведущего
func (n *node) fromLeader(from netip.AddrPort, m *p.GameMessage) {
	change := m.GetNodeRoleChange()
	if change != nil { // если пришло уведомление о смене роли - проверяем корректность полей
		valid := func(role *p.NodeRole) bool {
			return role == nil || *role == normal || *role == deputy || *role == master
		}
		if (change.SenderRole == nil && change.ReceiverRole == nil) || !valid(change.SenderRole) || !valid(change.ReceiverRole) || change.GetStateOrder() < 0 {
			return
		}
	}
	// если пакет пришёл не от текущего мастера - проверяем, не объявил ли заместитель новым мастером
	if from != n.key.addr {
		if n.g == nil {
			return
		}
		d := n.g.role(deputy)
		// убеждаемся, что отправитель - действительно текущий DEPUTY, это не я, и пакет адресован мне
		if d == nil || d.GetId() == n.self || endpoint(d) != from || d.GetId() != m.GetSenderId() || m.GetReceiverId() != n.self {
			return
		}
		// в таком пакете зам обязан сообщить, что теперь он MASTER
		if change == nil || change.GetSenderRole() != master || change.GetReceiverRole() == master {
			return
		}
		if change.GetStateOrder() <= n.g.order { //устаревшее переключение - подключ и игнорим
			n.confirm(from, m, n.self)
			return
		}
		n.follow(d) // переключаемся на нового лидера
	}
	if n.self == 0 { // если мы ещё не получили Ack на Join, но мастер уже прислал State или Error
		n.beforeAck(from, m)
		return
	}
	if m.GetSenderId() != n.leader || m.GetReceiverId() != n.self {
		return
	}
	switch {
	case m.GetError() != nil: // мастер отклонил наш запрос
		n.onError(from, m)
	case m.GetState() != nil: // пришло новое состояние игрового поля
		state := m.GetState().State
		var config *p.GameConfig
		if n.g != nil {
			config = n.g.config
		} else if n.joining != nil {
			config = n.joining.config
		}
		if config != nil { // конфиг поля у нас уже есть, можем полностью декодировать состояние
			g := decode(config, state, n.leader, from)
			if g == nil || g.player(n.self) == nil {
				return
			}
			n.touch(from)
			n.confirm(from, m, n.self)// шлём Ack на State
			if n.g == nil || g.order > n.g.order {// применяем состояние, только если оно новее текущего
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
	case m.GetPing() != nil:// мастер проверяет, что мы живы
		n.touch(from)
		n.confirm(from, m, n.self)
	case change != nil:// уведомление о смене сетевой роли
		n.touch(from)
		n.confirm(from, m, n.self)
		if n.g == nil {
			return
		}
		// старый мастер штатно вышел и передал нам права на мастера
		if change.GetReceiverRole() == master && change.GetSenderRole() == normal &&
			n.localRole() == deputy && change.GetStateOrder() > n.g.order {
			n.promote(change.GetStateOrder())
			return
		}
		// мастер назначил нас заместителем или понизил до NORMAL
		if change.GetStateOrder() > n.g.order && change.GetStateOrder() >= n.roleOrder &&
			change.ReceiverRole != nil && change.GetReceiverRole() != master {
			n.roleOrder, n.roleHint = change.GetStateOrder(), change.GetReceiverRole()
		}
	}
}

// проверяет ранний StateMsg
func (n *node) validEarlyState(m *p.GameMessage, from netip.AddrPort) bool {
	if n.key.addr.IsValid() && from != n.key.addr {
		return false
	}
	state := m.GetState().State
	players, ok := readPlayers(state.Players, m.GetSenderId(), from)// валидируем список игроков в пакете
	if !ok || state.GetStateOrder() < 0 || m.GetSenderId() == m.GetReceiverId() || m.GetReceiverId() <= 0 {
		return false
	}
	for _, pl := range players {// находим в списке игрока с ID получателя
		if pl.GetId() == m.GetReceiverId() {
			if n.self != 0 {
				return n.self == pl.GetId()
			}
			if pl.GetRole() == master {
				return false
			}
			if n.joining != nil {
				if req := n.joining.request.GetJoin(); req != nil {
					return pl.GetName() == req.GetPlayerName() && pl.GetType() == req.GetPlayerType()
				}
			}
			return true
		}
	}
	return false
}

// сохраняет буферизованный StateMsg во время подключения
func (n *node) buffer(m *p.GameMessage) {
	j := n.joining
	if old := j.buffered; old == nil || m.GetState().State.GetStateOrder() > old.GetState().State.GetStateOrder() {
		j.buffered = m
	}
}

// обрабатывает пакеты от мастера, пришедшие до получения Ack на наш JoinMsg
func (n *node) beforeAck(from netip.AddrPort, m *p.GameMessage) {
	j := n.joining
	if j == nil || !j.recoverUntil.IsZero() { 
		return
	}
	switch {
	case m.GetError() != nil && m.GetSenderId() > 0: // мастер отказал во входе
		n.onError(from, m)
	case m.GetState() != nil && n.validEarlyState(m, from): // StateMsg обогнал Ack на Join
		if j.config != nil && decode(j.config, m.GetState().State, m.GetSenderId(), from) == nil {
			return
		}
		n.confirm(from, m, m.GetReceiverId()) // подтверждаем State
		n.buffer(m)  // сохраняем State в буфер, пока не дойдёт Ack
	case m.GetPing() != nil && j.buffered != nil && m.GetSenderId() == j.buffered.GetSenderId() && m.GetReceiverId() == j.buffered.GetReceiverId():
		n.confirm(from, m, m.GetReceiverId()) // отвечаем на Ping от мастера, если уже видели от него валидный State
	}
}

// обрабатывает входящее сообщение об ошибке ErrorMsg от мастера
func (n *node) onError(from netip.AddrPort, m *p.GameMessage) {
	e := m.GetError()
	if !validName(e.GetErrorMessage(), 128) || e.GetRequestSeq() < 0 {
		return
	}
	request := n.outgoing[e.GetRequestSeq()] // ищем в очереди наш запрос, на который пришла ошибка
	if request == nil || request.addr != from || (request.msg.GetJoin() == nil && request.msg.GetPlayerStatusChange() == nil) {
		return
	}
	n.confirm(from, m, n.self) // подтверждаем получение ErrorMsg (шлём Ack)
	delete(n.outgoing, e.GetRequestSeq()) // убираем отклонённый запрос из очереди повторов
	n.flushDeferred()
	if request.msg.GetJoin() != nil {
		n.joining = nil
		n.message = e.GetErrorMessage()
		return
	}
	n.touch(from)
	n.message = e.GetErrorMessage()
}

// возвращает нашу актуальную роль в игре с учётом свежей подсказки из NodeRoleChangeMsg
func (n *node) localRole() p.NodeRole {
	if n.roleOrder >= 0 {
		return n.roleHint
	}
	return n.g.player(n.self).GetRole()
}

// переключает обычного игрока на нового МАСТЕРА при падении старого
func (n *node) follow(pl *p.GamePlayer) {
	old := n.key.addr //стар адрес упавшего мастера
	n.leader = pl.GetId() //меняем ID лидера на заместителя
	n.key.addr = endpoint(pl) //меняем адрес сервера в текущей сессии
	n.switching = true 
	n.roleOrder = -1
	delete(n.links, old) //удаляем мерт канал связи со старым мастером 
	n.touch(n.key.addr) //открываем связь с новым лидером
	for seq, item := range n.outgoing { // перебираем старые неподтверждённые пакеты
		if item.addr != old {
			continue
		}
		if item.msg.GetPing() != nil { // старые пинги просто выкидываем
			delete(n.outgoing, seq)
			continue
		}
		item.addr = n.key.addr
		item.msg.ReceiverId = pl.Id
		n.wire(item.addr, item.msg)
		item.sent = n.now
	}
	for _, item := range n.deferred {
		if item.addr == old {
			item.addr = n.key.addr
			item.msg.ReceiverId = pl.Id
		}
	}
}

//повышаем заместителя до нового МАСТЕРА при падении или выходе старого 
func (n *node) promote(order int32) {
	g := n.g
	previous := n.leader
	oldOutgoing := n.outgoing
	oldDeferred := n.deferred
	n.leader = n.self
	cheatID = n.self
	n.key.addr = netip.AddrPort{}
	n.roleOrder = -1
	n.switching = false
	n.leaving = nil
	n.links = make(map[netip.AddrPort]*link)
	n.outgoing = make(map[int64]*pending)
	n.deferred = nil
	g.player(n.self).Role = master.Enum()
	g.remove(previous)
	for _, pl := range g.players {
		if pl.GetId() != n.self && pl.GetRole() == deputy {
			pl.Role = normal.Enum()
		}
	}
	var pendingSelf []*pending
	for _, item := range oldOutgoing {
		pendingSelf = append(pendingSelf, item)
	}
	pendingSelf = append(pendingSelf, oldDeferred...)
	sort.Slice(pendingSelf, func(i, j int) bool {
		return pendingSelf[i].msg.GetMsgSeq() < pendingSelf[j].msg.GetMsgSeq()
	})
	for _, item := range pendingSelf {
		if st := item.msg.GetPlayerStatusChange(); st != nil {
			if _, ok := g.status(n.self, st.GetStatus()); !ok {
				n.message = "Нет места для новой змейки"
			}
		} else if steer := item.msg.GetSteer(); steer != nil {
			g.steer(n.self, steer.GetDirection())
		}
	}
	d := n.assignDeputy() // выбираем себе нового заместителя среди оставшихся
	if order <= g.order {
		if g.order == math.MaxInt32 {
			n.reset("Исчерпан счётчик состояний")
			return
		}
		order = g.order + 1
	}
	g.order = order
	n.nextTick = n.now.Add(n.interval()) // запускаем свой игровой таймер тиков
	n.nextAnnounce = n.now // сразу начинаем анонсировать игру в сеть от своего имени
	for _, pl := range g.players { // оповещаем всех остальных участников о смене мастера
		if pl.GetId() == n.self {
			continue
		}
		n.touch(endpoint(pl)) // заводим для каждого игрока живой канал связи
		var role *p.NodeRole
		if pl == d { // новому заму сразу сообщаем его новую роль
			role = deputy.Enum()
		}
		n.notify(pl, master.Enum(), role, g.order) // шлём NodeRoleChangeMsg
	}
	if n.g != nil { // сразу рассылаем всем актуальный снимок поля
		n.publish(false)
	}
}

// проставляет ID текущего лидера в ReceiverId и ставит пакет в очередь надёжной доставки мастеру
func (n *node) sendLeader(m *p.GameMessage) bool {
	if m == nil {
		return false
	}
	m.ReceiverId = proto.Int32(n.leader)
	return n.track(n.key.addr, m)
}

// обрабатывает нажатие клавиши поворота локальным игроком
func (n *node) steer(d p.Direction) {
	if n.g == nil || n.leaving != nil || n.g.player(n.self).GetStatus() != playing { // игнорируем ввод, если нет активной игры, мы в процессе выхода или наша змейка мертва
		return
	}
	if n.isMaster() { // если мы сами мастер - применяем поворот локально без сетевой пересылки
		n.g.steer(n.self, d)
		return
	}
	m := n.envelope() // формируем заготовку пакета с новым msg_seq и нашим SenderId
	if m == nil {
		return
	}
	m.Type = &p.GameMessage_Steer{Steer: &p.GameMessage_SteerMsg{Direction: d.Enum()}}
	n.sendLeader(m) // надёжно отправляем команду поворота мастеру
}

// переключает локального игрока между режимами игры и наблюдения
func (n *node) toggle() {
	if n.g == nil || n.leaving != nil {
		return
	}
	desired := playing // по умолчанию хотим войти в игру
	if n.g.player(n.self).GetStatus() == playing {
		desired = viewing
	}
	n.message = ""
	if n.isMaster() { // если мы сами мастер - меняем статус локально без сетевого запроса
		changed, ok := n.g.status(n.self, desired)
		if changed { // статус изменился - рассылаем всем свежий снимок поля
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
	for _, item := range n.deferred {
		if item.msg.GetPlayerStatusChange() != nil {
			return
		}
	}
	m := n.envelope() // формируем конверт пакета с новым msg_seq
	if m == nil {
		return
	}
	// упаковываем целевой статус в PlayerStatusChangeMsg
	m.Type = &p.GameMessage_PlayerStatusChange{PlayerStatusChange: &p.GameMessage_PlayerStatusChangeMsg{Status: desired.Enum()}}
	if !n.sendLeader(m) {
		n.deferred = append(n.deferred, &pending{n.key.addr, m, n.now})
	}
}

// запускает штатный выход из игры
func (n *node) leave() {
	if n.leaving != nil {
		return
	}
	if n.self == 0 || (n.isMaster() && n.g.role(deputy) == nil) {
		n.reset("")
		return
	}
	// создаём состояние мягкого выхода с таймаутом, чтобы не зависнуть навечно, если собеседник молчит
	n.leaving = &handoff{deadline: n.now.Add(silence)}
	n.message = "Выход из игры…"
	if n.isMaster() {
		n.leaving.seq = n.sendState(n.g.role(deputy), n.g.snapshot(n.self))
		return
	}
	m := n.envelope() // формируем конверт пакета с новым msg_seq
	if m == nil {
		return
	}
	m.Type = &p.GameMessage_Leave{Leave: &p.GameMessage_LeaveMsg{}} // упаковываем уведомление о выходе
	n.leaving.seq = m.GetMsgSeq()
	if !n.sendLeader(m) {
		n.deferred = append(n.deferred, &pending{n.key.addr, m, n.now})
	}
}

//главныйй тикер
func (n *node) timers(now time.Time) {
	n.now = now
	for key, v := range n.catalog { // удаляем из списка доступных игр сессии, от которых не было AnnouncementMsg дольше expiry
		if now.Sub(v.seen) >= expiry {
			delete(n.catalog, key)
		}
	}
	if n.key.name == "" { // если мы в главном меню - раз в секунду шлём DiscoverMsg центральному серверу
		if !now.Before(n.nextPoll) {
			n.discover(n.server)
			n.nextPoll = now.Add(time.Second)
		}
		return
	}
	if n.leaving != nil && !now.Before(n.leaving.deadline) { // если запущен мягкий выход из игры и вышел таймаут ожидания Ack - закрываем сессию принудительно
		n.reset(n.leaving.result)
		return
	}
	// обработка таймеров во время подключения к игре
	if j := n.joining; j != nil {
		if !j.recoverUntil.IsZero() {//поиск нового мастера если прошлый упал прям во время входа
			if !now.Before(j.recoverUntil) {
				n.reset("Игра не найдена после потери ведущего")
				return
			}
			// ищем в каталоге анонс с тем же именем игры, но уже с нового адреса
			for _, entry := range n.games() {
				if entry.key.name != n.key.name || entry.key == n.key || entry.seen.Before(j.recoverUntil.Add(-expiry)) {
					continue
				}
				n.key = entry.key
				j.config, j.buffered = entry.info.Config, nil
				j.deadline, j.recoverUntil = now.Add(5*time.Second), time.Time{}
				n.message = "Подключение…"
				n.touch(n.key.addr)
				n.track(n.key.addr, j.request) // заново отправляем JoinMsg уже новому мастеру
				break
			}
			if !now.Before(n.nextPoll) { // активно запрашиваем анонсы, чтобы быстрее найти нового мастера
				n.discover(n.server)
				n.nextPoll = now.Add(time.Second)
			}
		} else if !now.Before(j.deadline) { // истёк общий 5-секундный таймаут на подключение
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
			// вошли по имени игры, но Ack уже пришёл - каждые 500 мс запрашиваем у мастера AnnouncementMsg
			n.discover(n.key.addr)
			j.nextDiscover = now.Add(500 * time.Millisecond)
		}
	} else if n.g == nil {
		return
	}
	// у мастера проверка отвалившихся игроков, шаг симуляции поля и рассылка анонсов
	if n.isMaster() && n.leaving == nil {
		changed := false
		for addr, peer := range n.links { // проверяем, не молчит ли кто-то из игроков дольше silence
			if now.Sub(peer.seen) < silence {
				continue
			}
			for _, pl := range n.g.players {
				if pl.GetId() != n.self && endpoint(pl) == addr { 
					n.drop(addr, pl.GetId()) // удаляем пропавшего игрока и очищаем его змейку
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
		if !now.Before(n.nextTick) { //новый шаг
			n.g.tick()
			n.nextTick = n.nextTick.Add(n.interval())
			if !n.nextTick.After(now) {
				n.nextTick = now.Add(n.interval())
			}
			n.publish(true)
		}
		if !now.Before(n.nextAnnounce) { // раз в секунду публикуем анонс игры в multicast
			n.announce(group)
			n.nextAnnounce = now.Add(time.Second)
		}
	} else if !n.isMaster() && (n.self != 0 || (n.joining != nil && n.joining.recoverUntil.IsZero())) && n.leaving == nil {
		if peer := n.links[n.key.addr]; peer != nil && now.Sub(peer.seen) >= silence {
			switch {
			case n.joining != nil:
				n.self, n.leader = 0, 0
				delete(n.links, n.key.addr)
				clear(n.outgoing)
				n.deferred = nil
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
	n.flushDeferred()
	//повторно отправляем все неподтверждённые пакеты, если с прошлой отправки прошло >= retry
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
			n.wire(item.addr, item.msg) // переотправляем UDP-пакет с тем же msg_seq
			item.sent = now
		}
	}
	//если мы давно ничего не слали собеседнику, шлём PingMsg
	for addr, peer := range n.links {
		if now.Sub(peer.sent) < retry {
			continue
		}
		id := n.leader // для клиента собеседник всегда один — текущий лидер
		if n.isMaster() { // для мастера ищем ID игрока по его сетевому адресу addr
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
		n.track(addr, m) // отправляем Ping через очередь надёжной доставки
	}
}

// резолвит IPv4-адрес центрального сервера курса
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