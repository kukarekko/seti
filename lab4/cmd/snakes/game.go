package main

import (
	"math"
	"math/rand/v2"
	"net/netip"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	p "snakes-protocol/protocol"
)

const (
	master  = p.NodeRole_MASTER
	deputy  = p.NodeRole_DEPUTY
	normal  = p.NodeRole_NORMAL
	playing = p.PlayerStatus_PLAYING
	viewing = p.PlayerStatus_VIEWING
)

type cell struct{ x, y int }

var steps = [...]cell{{}, {0, -1}, {0, 1}, {-1, 0}, {1, 0}}

type snake struct {
	id   int32
	dir  p.Direction
	body []cell
}
type game struct {
	config      *p.GameConfig
	order, next int32
	players     []*p.GamePlayer
	snakes      []snake
	foods       map[cell]bool
	turns       map[int32]p.Direction
}

func validName(s string, limit int) bool { return len(s) > 0 && len(s) <= limit && utf8.ValidString(s) }
func validConfig(c *p.GameConfig) bool {
	return c != nil && c.GetWidth() >= 10 && c.GetWidth() <= 100 && c.GetHeight() >= 10 && c.GetHeight() <= 100 &&
		c.GetFoodStatic() >= 0 && c.GetFoodStatic() <= 10 && c.GetStateDelayMs() >= 100 && c.GetStateDelayMs() <= 3000
}
func validDir(d p.Direction) bool { return d >= p.Direction_UP && d <= p.Direction_RIGHT }
func (g *game) size() (int, int)  { return int(g.config.GetWidth()), int(g.config.GetHeight()) }
func (g *game) wrap(c cell) cell {
	w, h := g.size()
	return cell{(c.x%w + w) % w, (c.y%h + h) % h}
}
func (g *game) move(c cell, d p.Direction) cell {
	s := steps[d]
	return g.wrap(cell{c.x + s.x, c.y + s.y})
}
func (g *game) player(id int32) *p.GamePlayer {
	for _, player := range g.players {
		if player.GetId() == id {
			return player
		}
	}
	return nil
}
func (g *game) role(role p.NodeRole) *p.GamePlayer {
	for _, player := range g.players {
		if player.GetRole() == role {
			return player
		}
	}
	return nil
}
func (g *game) occupied() map[cell]bool {
	m := make(map[cell]bool)
	for _, s := range g.snakes {
		for _, c := range s.body {
			m[c] = true
		}
	}
	return m
}
func (g *game) spawn(id int32, random bool) (snake, bool) {
	if len(g.snakes) >= 4 {
		return snake{}, false
	}
	w, h := g.size()
	occupied := g.occupied()
	start, direction := 0, 0
	if random {
		start = rand.IntN(w * h)
		direction = rand.IntN(4)
	}
	for i := 0; i < w*h; i++ {
		index := (start + i) % (w * h)
		head := cell{index % w, index / w}
		if g.foods[head] {
			continue
		}
		clear := true
		for dy := -2; dy <= 2 && clear; dy++ {
			for dx := -2; dx <= 2; dx++ {
				if occupied[g.wrap(cell{head.x + dx, head.y + dy})] {
					clear = false
					break
				}
			}
		}
		if !clear {
			continue
		}
		for j := 0; j < 4; j++ {
			d := p.Direction(1 + (direction+j)%4)
			step := steps[d]
			tail := g.wrap(cell{head.x - step.x, head.y - step.y})
			if !g.foods[tail] {
				return snake{id, d, []cell{head, tail}}, true
			}
		}
	}
	return snake{}, false
}
func (g *game) target() int { return int(g.config.GetFoodStatic()) + len(g.snakes) }
func (g *game) refill() {
	if len(g.foods) >= g.target() {
		return
	}
	occupied := g.occupied()
	w, h := g.size()
	empty := make([]cell, 0, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := cell{x, y}
			if !occupied[c] && !g.foods[c] {
				empty = append(empty, c)
			}
		}
	}
	for len(g.foods) < g.target() && len(empty) > 0 {
		i := rand.IntN(len(empty))
		g.foods[empty[i]] = true
		empty[i] = empty[len(empty)-1]
		empty = empty[:len(empty)-1]
	}
}
func (g *game) add(name string, addr netip.AddrPort, status p.PlayerStatus, kind p.PlayerType, role p.NodeRole) *p.GamePlayer {
	if len(g.players) >= 6 || g.next == math.MaxInt32 {
		return nil
	}
	if status == playing {
		s, ok := g.spawn(g.next, true)
		if !ok {
			return nil
		}
		g.snakes = append(g.snakes, s)
	}
	player := &p.GamePlayer{Name: proto.String(name), Id: proto.Int32(g.next), Status: status.Enum(), Type: kind.Enum(), Role: role.Enum(), Score: proto.Int32(0)}
	if addr.IsValid() {
		player.IpAddress = proto.String(addr.Addr().String())
		player.Port = proto.Int32(int32(addr.Port()))
	}
	g.next++
	g.players = append(g.players, player)
	g.refill()
	return player
}
func (g *game) removeSnake(id int32) {
	for i, s := range g.snakes {
		if s.id == id {
			g.snakes = append(g.snakes[:i], g.snakes[i+1:]...)
			break
		}
	}
	delete(g.turns, id)
	delete(extraGrow, id)
}
func (g *game) remove(id int32) {
	g.removeSnake(id)
	for i, pl := range g.players {
		if pl.GetId() == id {
			g.players = append(g.players[:i], g.players[i+1:]...)
			break
		}
	}
	g.refill()
}
func (g *game) status(id int32, status p.PlayerStatus) (changed, ok bool) {
	pl := g.player(id)
	if pl == nil {
		return false, false
	}
	if pl.GetStatus() == status {
		return false, true
	}
	if status == playing {
		s, ok := g.spawn(id, true)
		if !ok {
			return false, false
		}
		g.snakes = append(g.snakes, s)
	} else {
		g.removeSnake(id)
	}
	pl.Status = status.Enum()
	g.refill()
	return true, true
}
func (g *game) steer(id int32, d p.Direction) bool {
	for _, s := range g.snakes {
		if s.id == id && g.move(s.body[0], d) != s.body[1] {
			g.turns[id] = d
			return true
		}
	}
	return false
}
func (g *game) point(id int32) {
	pl := g.player(id)
	if pl != nil && pl.GetScore() < math.MaxInt32 {
		*pl.Score = pl.GetScore() + 1
	}
}
func (g *game) tick() {
	eaten := make(map[cell]bool)
	for i := range g.snakes {
		s := &g.snakes[i]
		if d, ok := g.turns[s.id]; ok {
			s.dir = d
		}
		head := g.move(s.body[0], s.dir)
		length := len(s.body)
		grew := false
		if g.foods[head] {
			g.point(s.id)
			addFoodBonus(g, s.id)
			eaten[head] = true
			grew = true
		} else if extraGrow[s.id] > 0 {
			extraGrow[s.id]--
			grew = true
		}
		if grew && length < 32 {
			length++
		}
		s.body = append([]cell{head}, s.body[:length-1]...)
	}
	clear(g.turns)
	for c := range eaten {
		delete(g.foods, c)
	}
	dead := make(map[int32]bool)
	for _, s := range g.snakes {
		for _, other := range g.snakes {
			body := other.body
			if s.id == other.id {
				body = body[1:]
			}
			for _, c := range body {
				if c == s.body[0] {
					dead[s.id] = true
					if s.id != other.id {
						g.point(other.id)
					}
					break
				}
			}
		}
	}
	for id := range dead {
		g.removeSnake(id)
		if pl := g.player(id); pl != nil {
			pl.Status = viewing.Enum()
		}
	}
	g.refill()
}
func coord(c cell) *p.GameState_Coord {
	r := &p.GameState_Coord{}
	if c.x != 0 {
		r.X = proto.Int32(int32(c.x))
	}
	if c.y != 0 {
		r.Y = proto.Int32(int32(c.y))
	}
	return r
}
func endpoint(pl *p.GamePlayer) netip.AddrPort {
	if pl == nil {
		return netip.AddrPort{}
	}
	ip, err := netip.ParseAddr(pl.GetIpAddress())
	port := pl.GetPort()
	if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || port <= 0 || port > 65535 {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(ip, uint16(port))
}
func (g *game) wirePlayers(self int32) *p.GamePlayers {
	result := &p.GamePlayers{}
	for _, pl := range g.players {
		cp := proto.CloneOf(pl)
		if pl.GetId() == self {
			cp.IpAddress = nil
			cp.Port = nil
		}
		result.Players = append(result.Players, cp)
	}
	return result
}

func (g *game) snapshot(self int32) *p.GameState {
	result := &p.GameState{StateOrder: proto.Int32(g.order), NextPlayerId: proto.Int32(g.next), Players: g.wirePlayers(self)}
	for c := range g.foods {
		result.Foods = append(result.Foods, coord(c))
	}
	for _, s := range g.snakes {
		points := []*p.GameState_Coord{coord(s.body[0])}
		var segment, previous cell
		for i := 1; i < len(s.body); i++ {
			var step cell
			for d := p.Direction_UP; d <= p.Direction_RIGHT; d++ {
				if g.move(s.body[i-1], d) == s.body[i] {
					step = steps[d]
					break
				}
			}
			if i > 1 && step != previous {
				points = append(points, coord(segment))
				segment = cell{}
			}
			segment.x += step.x
			segment.y += step.y
			previous = step
		}
		points = append(points, coord(segment))
		result.Snakes = append(result.Snakes, &p.GameState_Snake{PlayerId: proto.Int32(s.id), HeadDirection: s.dir.Enum(), Points: points})
	}
	return result
}

func validStatus(s p.PlayerStatus) bool { 
	return s == playing || s == viewing 
}

func validType(t p.PlayerType) bool     { 
	return t == p.PlayerType_HUMAN || t == p.PlayerType_ROBOT 
}

func readPlayers(list *p.GamePlayers, sender int32, from netip.AddrPort) ([]*p.GamePlayer, bool) {
	if len(list.GetPlayers()) < 1 || len(list.GetPlayers()) > 6 {
		return nil, false
	}
	ids := map[int32]bool{}
	ends := map[netip.AddrPort]bool{}
	var players []*p.GamePlayer
	masters, deputies, active := 0, 0, 0
	for _, raw := range list.GetPlayers() {
		pl := proto.CloneOf(raw)
		id := pl.GetId()
		if id <= 0 || ids[id] || !validName(pl.GetName(), 24) || !validStatus(pl.GetStatus()) || !validType(pl.GetType()) || pl.GetScore() < 0 {
			return nil, false
		}
		ids[id] = true
		switch pl.GetRole() {
		case master:
			masters++
			if id != sender {
				return nil, false
			}
		case deputy:
			deputies++
		case normal:
		default:
			return nil, false
		}
		if id == sender {
			if pl.IpAddress != nil || pl.Port != nil {
				return nil, false
			}
			pl.IpAddress = proto.String(from.Addr().String())
			pl.Port = proto.Int32(int32(from.Port()))
		}
		addr := endpoint(pl)
		if !addr.IsValid() || ends[addr] {
			return nil, false
		}
		ends[addr] = true
		if pl.GetStatus() == playing {
			active++
		}
		players = append(players, pl)
	}
	if masters != 1 || deputies > 1 || (len(players) >= 2 && deputies != 1) || active > 4 {
		return nil, false
	}
	return players, true
}
func decode(c *p.GameConfig, state *p.GameState, sender int32, from netip.AddrPort) *game {
	if state.GetStateOrder() < 0 || state.GetNextPlayerId() <= 0 || len(state.Snakes) > 4 || len(state.Foods) > int(c.GetFoodStatic())+4 {
		return nil
	}
	players, ok := readPlayers(state.Players, sender, from)
	if !ok {
		return nil
	}
	g := &game{config: c, order: state.GetStateOrder(), next: state.GetNextPlayerId(), players: players, foods: make(map[cell]bool), turns: make(map[int32]p.Direction)}
	seen := map[int32]bool{}
	occupied := map[cell]bool{}
	w, h := g.size()
	absolute := func(v *p.GameState_Coord) (cell, bool) {
		result := cell{int(v.GetX()), int(v.GetY())}
		return result, result.x >= 0 && result.x < w && result.y >= 0 && result.y < h
	}
	for _, wire := range state.Snakes {
		id, d := wire.GetPlayerId(), wire.GetHeadDirection()
		pl := g.player(id)
		if pl == nil || pl.GetStatus() != playing || seen[id] || !validDir(d) || len(wire.Points) < 2 || len(wire.Points) > 32 {
			return nil
		}
		head, ok := absolute(wire.Points[0])
		if !ok || occupied[head] {
			return nil
		}
		body := []cell{head}
		occupied[head] = true
		for _, v := range wire.Points[1:] {
			x, y := int(v.GetX()), int(v.GetY())
			if (x == 0) == (y == 0) || x < -31 || x > 31 || y < -31 || y > 31 {
				return nil
			}
			dx, dy := 0, 0
			if x != 0 {
				dx = x / abs(x)
			}
			if y != 0 {
				dy = y / abs(y)
			}
			for range abs(x) + abs(y) {
				last := body[len(body)-1]
				next := g.wrap(cell{last.x + dx, last.y + dy})
				if occupied[next] || len(body) == 32 {
					return nil
				}
				occupied[next] = true
				body = append(body, next)
			}
		}
		step := steps[d]
		if g.wrap(cell{head.x - step.x, head.y - step.y}) != body[1] {
			return nil
		}
		g.snakes = append(g.snakes, snake{id, d, body})
		seen[id] = true
	}
	for _, pl := range players {
		if pl.GetId() >= g.next || (pl.GetStatus() == playing) != seen[pl.GetId()] {
			return nil
		}
	}
	for _, f := range state.Foods {
		at, ok := absolute(f)
		if !ok || occupied[at] || g.foods[at] {
			return nil
		}
		g.foods[at] = true
	}
	return g
}
func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}