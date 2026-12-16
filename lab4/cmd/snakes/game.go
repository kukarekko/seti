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
	master = p.NodeRole_MASTER //мастер
	deputy = p.NodeRole_DEPUTY //заместитель 
	normal = p.NodeRole_NORMAL //обычный 
	playing = p.PlayerStatus_PLAYING //игрок сейчас живой 
	viewing = p.PlayerStatus_VIEWING // сейчас наблюдатель
)

type cell struct{ x, y int } //координата клетки на поле

var steps = [...]cell{{}, {0, -1}, {0, 1}, {-1, 0}, {1, 0}} //вперед назад влево вправо

//состояние одной змейки
type snake struct {
	id int32
	dir p.Direction
	body []cell
}

//состояние сессии
type game struct {
	config *p.GameConfig
	order, next int32
	players []*p.GamePlayer
	snakes []snake
	foods map[cell]bool
	turns map[int32]p.Direction
}

func validName(s string, limit int) bool { //имя норм
	return len(s) > 0 && len(s) <= limit && utf8.ValidString(s) 

}
func validConfig(c *p.GameConfig) bool { //настройки игры норм
	return c != nil && c.GetWidth() >= 10 && c.GetWidth() <= 100 && c.GetHeight() >= 10 && c.GetHeight() <= 100 &&
		c.GetFoodStatic() >= 0 && c.GetFoodStatic() <= 10 && c.GetStateDelayMs() >= 100 && c.GetStateDelayMs() <= 3000
}

func validDir(d p.Direction) bool { //то что номер направления в допустимом диапозоне
	return d >= p.Direction_UP && d <= p.Direction_RIGHT 
}

func (g *game) size() (int, int)  { //шир и выс
	return int(g.config.GetWidth()), int(g.config.GetHeight()) 
}

func (g *game) wrap(c cell) cell { //зацикливает координаты поля 
	w, h := g.size()
	return cell{(c.x%w + w) % w, (c.y%h + h) % h}
}

func (g *game) move(c cell, d p.Direction) cell { //сдвиг клетки
	s := steps[d]
	return g.wrap(cell{c.x + s.x, c.y + s.y})
}

//ищет участника по уникальному id, если не нашел то nil
func (g *game) player(id int32) *p.GamePlayer {
	for _, player := range g.players {
		if player.GetId() == id {
			return player
		}
	}
	return nil
}

//ищет первого игрока с заданной сетевой ролью (MASTER или DEPUTY)
func (g *game) role(role p.NodeRole) *p.GamePlayer {
	for _, player := range g.players {
		if player.GetRole() == role {
			return player
		}
	}
	return nil
}

//множество всех занятых сейчас клеток
func (g *game) occupied() map[cell]bool {
	m := make(map[cell]bool)
	for _, s := range g.snakes {
		for _, c := range s.body {
			m[c] = true
		}
	}
	return m
}

//пытается найти свободный квадрат 5 на 5 
func (g *game) spawn(id int32, random bool) (snake, bool) {
	if len(g.snakes) >= 4 { //не больше 4 змеек на поле
		return snake{}, false
	}

	w, h := g.size()
	occupied := g.occupied()
	start, direction := 0, 0
	if random {
		start = rand.IntN(w * h) //случ стартовая клетка
		direction = rand.IntN(4) //случ начальное направление
	}
	for i := 0; i < w*h; i++ {
		index := (start + i) % (w * h)
		head := cell{index % w, index / w} //центр кв (кандидат для головы)
		if g.foods[head] { //(не еда)
			continue
		}
		clear := true
		for dy := -2; dy <= 2 && clear; dy++ { //проверяем что квадрат 5 на 5 вокруг головы без змеек 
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
		for j := 0; j < 4; j++ { //перебираем 4 направления чтобы поставить хвост сбоку от головы ( не на еде)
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

//вычисление нужного количества еды на поле
func (g *game) target() int { 
	return int(g.config.GetFoodStatic()) + len(g.snakes) 
}

//раставляет съеденую еду
func (g *game) refill() {
	if len(g.foods) >= g.target() { //если уже достаточно
		return
	}
	occupied := g.occupied() //занятые змейками
	w, h := g.size()
	empty := make([]cell, 0, w*h)
	for y := 0; y < h; y++ { //все свободные клетки
		for x := 0; x < w; x++ {
			c := cell{x, y}
			if !occupied[c] && !g.foods[c] {
				empty = append(empty, c)
			}
		}
	}
	//случайно ставим еду пока нужно 
	for len(g.foods) < g.target() && len(empty) > 0 {
		i := rand.IntN(len(empty))
		g.foods[empty[i]] = true
		empty[i] = empty[len(empty)-1]
		empty = empty[:len(empty)-1]
	}
}

//добавляем нового игрока в сессию и добавляем на поле змейку если PLAYING
func (g *game) add(name string, addr netip.AddrPort, status p.PlayerStatus, kind p.PlayerType, role p.NodeRole) *p.GamePlayer {
	if len(g.players) >= 6 || g.next == math.MaxInt32 { //если больше 6 игроков либо закончились айди
		return nil
	}
	if status == playing { //если не наблюдатель, ищем квадрат 5 на 5
		s, ok := g.spawn(g.next, true)
		if !ok {
			return nil
		}
		g.snakes = append(g.snakes, s)
	}
	player := &p.GamePlayer{Name: proto.String(name), Id: proto.Int32(g.next), Status: status.Enum(), Type: kind.Enum(), Role: role.Enum(), Score: proto.Int32(0)}
	if addr.IsValid() { //заполняем ip и порт для удалённого игрока
		player.IpAddress = proto.String(addr.Addr().String())
		player.Port = proto.Int32(int32(addr.Port()))
	}
	g.next++ //счетчик id
	g.players = append(g.players, player)
	g.refill() //докладываем еду
	return player
}

//удаление змейки с поля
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

//удаление игрока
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

//смена игрового статуса (игрок смотритель)
func (g *game) status(id int32, status p.PlayerStatus) (changed, ok bool) {
	pl := g.player(id)
	if pl == nil {
		return false, false
	}
	if pl.GetStatus() == status { //уже в нужном статусе
		return false, true
	}
	if status == playing { //из наблюдателя в игру 
		s, ok := g.spawn(id, true)
		if !ok {
			return false, false
		}
		g.snakes = append(g.snakes, s)
	} else {             //переход в режим наблюдателя
		g.removeSnake(id)
	}
	pl.Status = status.Enum() //обновляем статус игрока
	g.refill() //новая еда
	return true, true
}

//записывает команду поворота для змейки на след тик 
func (g *game) steer(id int32, d p.Direction) bool {
	for _, s := range g.snakes {
		if s.id == id && g.move(s.body[0], d) != s.body[1] { //у игрока есть жив змейка и поворот не на 180
			g.turns[id] = d
			return true
		}
	}
	return false
}

//+1 очко
func (g *game) point(id int32) {
	pl := g.player(id)
	if pl != nil && pl.GetScore() < math.MaxInt32 {
		*pl.Score = pl.GetScore() + 1
	}
}

//1 шаг
func (g *game) tick() {
	eaten := make(map[cell]bool) //съеденные клетки на этом шаге

	//движение всех змеек и проверка поедания еды
	for i := range g.snakes { 
		s := &g.snakes[i]
		if d, ok := g.turns[s.id]; ok { //поворот 
			s.dir = d
		}
		head := g.move(s.body[0], s.dir) //новая координата головы
		length := len(s.body)
		grew := false
		if g.foods[head] { //голова на клетке с едой
			g.point(s.id)
			addFoodBonus(g, s.id) //если чит
			eaten[head] = true 
			grew = true
		} else if extraGrow[s.id] > 0 { //еды нет, но остался отложенный рост от чита 
			extraGrow[s.id]--
			grew = true
		}
		if grew && length < 100 { //если змейка выросла и не достигла лимита, старый хвост оставляем на месте
			length++
		}
		s.body = append([]cell{head}, s.body[:length-1]...) //новая голова + старое тело
	}
	clear(g.turns)
	for c := range eaten {
		delete(g.foods, c) //удаляем съеденные яблоки 
	}

	//проверка столкновений 
	dead := make(map[int32]bool) //id змеек погибших на этом тике
	for _, s := range g.snakes {
		for _, other := range g.snakes {
			body := other.body
			if s.id == other.id { //проверка врезания в себя 
				body = body[1:]
			}
			for _, c := range body { //в другого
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
	for id := range dead { //удаление погибших змеек 
		g.removeSnake(id)
		if pl := g.player(id); pl != nil {
			pl.Status = viewing.Enum()
			pl.Score = proto.Int32(0)
		}
	}
	g.refill() //докладываем еду 
}

//переводит внутреннюю cell(клетку) в protobuf-структуру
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

//достает ipv4 адрес и порт из протобуф структуры и проверяет их на валидность
func endpoint(pl *p.GamePlayer) netip.AddrPort {
	if pl == nil {
		return netip.AddrPort{}
	}
	ip, err := netip.ParseAddr(pl.GetIpAddress()) //парсим
	port := pl.GetPort()
	if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || port <= 0 || port > 65535 {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(ip, uint16(port)) //собираем пару IP:port для отправки юдп пакетов
}

//готовит список игроков для отправки по сети
func (g *game) wirePlayers(self int32) *p.GamePlayers {
	result := &p.GamePlayers{}
	for _, pl := range g.players {
		cp := proto.CloneOf(pl) //клонируем игрока, чтобы не стереть его адрес в локальном списке
		if pl.GetId() == self {
			cp.IpAddress = nil
			cp.Port = nil
		}
		result.Players = append(result.Players, cp)
	}
	return result
}

//собирает текущее сотояние игры в протобуф структуру для отправки по сети
func (g *game) snapshot(self int32) *p.GameState {
	result := &p.GameState{StateOrder: proto.Int32(g.order), NextPlayerId: proto.Int32(g.next), Players: g.wirePlayers(self)} //заголовок сессии 

	//перекладываем все координаты еды из map[cell]bool в сетевой формат 
	for c := range g.foods { 
		result.Foods = append(result.Foods, coord(c))
	}
	//сжимаем каждую змейку в формат ключевых точек протокола
	for _, s := range g.snakes {
		points := []*p.GameState_Coord{coord(s.body[0])} // 1 эл абсолютные координаты головы на поле 
		var segment, previous cell

		for i := 1; i < len(s.body); i++ {
			var step cell
			for d := p.Direction_UP; d <= p.Direction_RIGHT; d++ {  //Определяем, в какую сторону нужно шагнуть от клетки i-1, чтобы попасть в i
				if g.move(s.body[i-1], d) == s.body[i] {
					step = steps[d]
					break
				}
			}
			//если направление шага изменилось, сохраняет накопленный прямой отрезок и начинает новый
			if i > 1 && step != previous {
				points = append(points, coord(segment))
				segment = cell{}
			}
			segment.x += step.x
			segment.y += step.y
			previous = step
		}
		points = append(points, coord(segment)) // добавляем последний отрезок до самого хвоста
		result.Snakes = append(result.Snakes, &p.GameState_Snake{PlayerId: proto.Int32(s.id), HeadDirection: s.dir.Enum(), Points: points})
	}
	return result
}

//статус игрока 1 из допустимых
func validStatus(s p.PlayerStatus) bool { 
	return s == playing || s == viewing 
}
 //тип  игрока -бот или человек
func validType(t p.PlayerType) bool     { 
	return t == p.PlayerType_HUMAN || t == p.PlayerType_ROBOT 
}

//разбирает и валидирует список игроков из входного пакета 
func readPlayers(list *p.GamePlayers, sender int32, from netip.AddrPort) ([]*p.GamePlayer, bool) {
	if len(list.GetPlayers()) < 1 || len(list.GetPlayers()) > 6 { //от 1 до 6 игроков
		return nil, false
	}
	ids := map[int32]bool{} //для проверки уникальности id 
	ends := map[netip.AddrPort]bool{} //для проверки уникальности пар IP:port
	var players []*p.GamePlayer
	masters, deputies, active := 0, 0, 0
	for _, raw := range list.GetPlayers() {
		pl := proto.CloneOf(raw)
		id := pl.GetId()
		if id <= 0 || ids[id] || !validName(pl.GetName(), 24) || !validStatus(pl.GetStatus()) || !validType(pl.GetType()) || pl.GetScore() < 0 {
			return nil, false
		}
		ids[id] = true
		switch pl.GetRole() { //master только 1 и обязон совпадать с отправителем пакета 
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
		// у отправителя пакета поля IpAddress Port в списке должны быть пустыми
		if id == sender {
			if pl.IpAddress != nil || pl.Port != nil {
				return nil, false
			}
			pl.IpAddress = proto.String(from.Addr().String())
			pl.Port = proto.Int32(int32(from.Port()))
		}
		//проверяем что у каждого игрока валидный и уникальный IP:port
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
	if masters != 1 || deputies > 1 || (len(players) >= 2 && deputies != 1) || active > 4 { //проверка что мастер, заместитель один
		return nil, false
	}
	return players, true
}

//востанавливает внутреннюю структуру game из сетевого протобуф пакета 
func decode(c *p.GameConfig, state *p.GameState, sender int32, from netip.AddrPort) *game {
	if state.GetStateOrder() < 0 || state.GetNextPlayerId() <= 0 || len(state.Snakes) > 4 || len(state.Foods) > int(c.GetFoodStatic())+4 {
		return nil
	}
	players, ok := readPlayers(state.Players, sender, from)
	if !ok {
		return nil
	}
	g := &game{config: c, order: state.GetStateOrder(), next: state.GetNextPlayerId(), players: players, foods: make(map[cell]bool), turns: make(map[int32]p.Direction)}

	seen := map[int32]bool{} //id игроков, для которых уже востановили змейку
	occupied := map[cell]bool{} //занятые позиции
	w, h := g.size()

	//проверяет что абсолютная координата лежит в границах
	absolute := func(v *p.GameState_Coord) (cell, bool) {
		result := cell{int(v.GetX()), int(v.GetY())}
		return result, result.x >= 0 && result.x < w && result.y >= 0 && result.y < h
	}

	//разворачиваем каждую змейку из сжатыъх ключевых точек
	for _, wire := range state.Snakes {
		id, d := wire.GetPlayerId(), wire.GetHeadDirection()
		pl := g.player(id)
		//у змеек должен быть живой игрок владелец, валидное направление и мин 2 точки
		if pl == nil || pl.GetStatus() != playing || seen[id] || !validDir(d) || len(wire.Points) < 2 || len(wire.Points) > 32 {
			return nil
		}
		head, ok := absolute(wire.Points[0]) //1 точка абсолют координаты головы 
		if !ok || occupied[head] {
			return nil
		}
		body := []cell{head}
		occupied[head] = true
		// остальные точки это относительные векторы смещения вдоль прямых участков тела
		for _, v := range wire.Points[1:] {
			x, y := int(v.GetX()), int(v.GetY())
			//отрезок строго горизон или строго вертикален
			if (x == 0) == (y == 0) || x < -31 || x > 31 || y < -31 || y > 31 {
				return nil
			}
			//единич шаг
			dx, dy := 0, 0
			if x != 0 {
				dx = x / abs(x)
			}
			if y != 0 {
				dy = y / abs(y)
			}
			//шагаем и добавляем клетки в тело 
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
		//проверяем что направление головы не смотрит назад себе в голову
		step := steps[d]
		if g.wrap(cell{head.x - step.x, head.y - step.y}) != body[1] {
			return nil
		}
		g.snakes = append(g.snakes, snake{id, d, body})
		seen[id] = true
	}
	//сверяем список игроков со списком змеек 
	for _, pl := range players {
		if pl.GetId() >= g.next || (pl.GetStatus() == playing) != seen[pl.GetId()] {
			return nil
		}
	} 
	//востанавливаем яблоки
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