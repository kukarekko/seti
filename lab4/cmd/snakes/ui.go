package main

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
	"github.com/hajimehoshi/ebiten/v2/text/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"golang.org/x/image/font/gofont/goregular"
	"google.golang.org/protobuf/proto"

	p "snakes-protocol/protocol"
)

const (
	winW     = 1120
	winH     = 720
	sidebarW = 330
	pad      = 16
)

var (
	colBg        = color.RGBA{18, 22, 30, 255}
	colPanel     = color.RGBA{26, 32, 44, 255}
	colCard      = color.RGBA{34, 42, 58, 255}
	colCardSel   = color.RGBA{46, 62, 88, 255}
	colBorder    = color.RGBA{58, 70, 94, 255}
	colAccent    = color.RGBA{72, 187, 120, 255}
	colAccentDim = color.RGBA{47, 133, 90, 255}
	colBtn       = color.RGBA{45, 55, 72, 255}
	colBtnHover  = color.RGBA{62, 76, 98, 255}
	colDanger    = color.RGBA{229, 62, 62, 255}
	colText      = color.RGBA{237, 242, 247, 255}
	colMuted     = color.RGBA{160, 174, 192, 255}
	colGridA     = color.RGBA{24, 30, 40, 255}
	colGridB     = color.RGBA{28, 35, 47, 255}
	colFood      = color.RGBA{245, 101, 101, 255}

	snakePalette = []color.RGBA{
		{72, 187, 120, 255},
		{66, 153, 225, 255},
		{237, 137, 54, 255},
		{159, 122, 234, 255},
		{56, 178, 172, 255},
		{236, 201, 75, 255},
	}
)

type rect struct{ x, y, w, h float32 }

func (r rect) contains(mx, my int) bool {
	x, y := float32(mx), float32(my)
	return x >= r.x && x <= r.x+r.w && y >= r.y && y <= r.y+r.h
}

type button struct {
	box    rect
	label  string
	accent bool
	danger bool
	action func()
}

type field struct {
	label, value string
	limit        int
	numeric      bool
	box          rect
}

type form struct {
	kind   rune
	fields []field
	index  int
	entry  listing
}

type uiApp struct {
	node       *node
	cancel     context.CancelFunc
	servers    chan netip.AddrPort
	fontSm     *text.GoTextFace
	fontMd     *text.GoTextFace
	fontLg     *text.GoTextFace
	selected   gameKey
	form       *form
	name       string
	camera     cell
	cameraName string
	cameraID   int32
	watching   bool
	quitting   bool
	buttons    []button
	rowBoxes   []rect
}

func loadFontSource() (*text.GoTextFaceSource, error) {
	candidates := []string{
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
		"/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf",
		"/System/Library/Fonts/Supplemental/Arial.ttf",
		"C:\\Windows\\Fonts\\arial.ttf",
	}
	for _, path := range candidates {
		if data, err := os.ReadFile(path); err == nil {
			if src, err := text.NewGoTextFaceSource(bytes.NewReader(data)); err == nil {
				return src, nil
			}
		}
	}
	return text.NewGoTextFaceSource(bytes.NewReader(goregular.TTF))
}

func newUIApp(n *node, cancel context.CancelFunc, servers chan netip.AddrPort) (*uiApp, error) {
	src, err := loadFontSource()
	if err != nil {
		return nil, err
	}
	return &uiApp{
		node:    n,
		cancel:  cancel,
		servers: servers,
		fontSm:  &text.GoTextFace{Source: src, Size: 13},
		fontMd:  &text.GoTextFace{Source: src, Size: 16},
		fontLg:  &text.GoTextFace{Source: src, Size: 22},
		name:    "Player",
	}, nil
}

func (u *uiApp) Layout(outsideWidth, outsideHeight int) (int, int) {
	return winW, winH
}

func (u *uiApp) selection(list []listing) int {
	for i, v := range list {
		if v.key == u.selected {
			return i
		}
	}
	if len(list) > 0 {
		u.selected = list[0].key
		return 0
	}
	return -1
}

func (u *uiApp) openForm(kind rune, entry listing) {
	f := &form{
		kind:   kind,
		fields: []field{{label: "Имя игрока", value: u.name, limit: 24}},
		entry:  entry,
	}
	if kind == 'n' || kind == 'c' {
		f.fields = append(f.fields, field{label: "Имя игры", value: "Snake", limit: 32})
	}
	if kind == 'n' {
		f.fields = append(f.fields,
			field{label: "Ширина (10–100)", value: "30", limit: 3, numeric: true},
			field{label: "Высота (10–100)", value: "20", limit: 3, numeric: true},
			field{label: "Запас еды (0–10)", value: "2", limit: 2, numeric: true},
			field{label: "Ход, мс (100–3000)", value: "250", limit: 4, numeric: true},
		)
	}
	u.form = f
	u.node.message = ""
}

func (u *uiApp) submit() {
	f := u.form
	n := u.node
	name := strings.TrimSpace(f.fields[0].value)
	if !validName(name, 24) {
		n.message = "Введите имя игрока (до 24 байт UTF-8)"
		return
	}
	u.name = name
	switch f.kind {
	case 'n':
		config := &p.GameConfig{}
		for i, dest := range []**int32{&config.Width, &config.Height, &config.FoodStatic, &config.StateDelayMs} {
			value, err := strconv.ParseInt(strings.TrimSpace(f.fields[i+2].value), 10, 32)
			if err != nil {
				n.message = "Параметры поля должны быть целыми числами"
				return
			}
			*dest = proto.Int32(int32(value))
		}
		if !validConfig(config) {
			n.message = "Поле 10–100, еда 0–10, ход 100–3000 мс"
			return
		}
		gameName := strings.TrimSpace(f.fields[1].value)
		if !validName(gameName, 32) {
			n.message = "Введите имя игры (до 32 байт UTF-8)"
			return
		}
		n.create(gameName, name, config)
	case 'c':
		gameName := strings.TrimSpace(f.fields[1].value)
		if !n.server.IsValid() || !validName(gameName, 32) {
			n.message = "Введите имя игры и дождитесь адреса сервера курса"
			return
		}
		n.join(gameKey{gameName, n.server}, name, playing, nil)
	default:
		status := playing
		if f.kind == 'v' {
			status = viewing
		}
		n.join(f.entry.key, name, status, f.entry.info.Config)
	}
	u.form = nil
}

func (u *uiApp) moveDir(d p.Direction) {
	n := u.node
	if n.g == nil {
		return
	}
	if n.g.player(n.self).GetStatus() == playing {
		n.steer(d)
		return
	}
	w, h := n.g.size()
	step := steps[d]
	u.camera.x = min(max(0, u.camera.x+step.x), w-1)
	u.camera.y = min(max(0, u.camera.y+step.y), h-1)
}

func (u *uiApp) handleFormInput() {
	f := u.form
	if inpututil.IsKeyJustPressed(ebiten.KeyEscape) {
		u.form = nil
		u.node.message = ""
		return
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyUp) {
		f.index = (f.index + len(f.fields) - 1) % len(f.fields)
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyDown) || inpututil.IsKeyJustPressed(ebiten.KeyTab) {
		f.index = (f.index + 1) % len(f.fields)
	}
	if inpututil.IsKeyJustPressed(ebiten.KeyEnter) || inpututil.IsKeyJustPressed(ebiten.KeyNumpadEnter) {
		if f.index == len(f.fields)-1 {
			u.submit()
		} else {
			f.index++
		}
		return
	}
	val := &f.fields[f.index].value
	if inpututil.IsKeyJustPressed(ebiten.KeyBackspace) || repeatingKey(ebiten.KeyBackspace) {
		if len(*val) > 0 {
			_, size := utf8.DecodeLastRuneInString(*val)
			*val = (*val)[:len(*val)-size]
		}
	}
	for _, r := range ebiten.AppendInputChars(nil) {
		if !unicode.IsPrint(r) {
			continue
		}
		if f.fields[f.index].numeric && (r < '0' || r > '9') {
			continue
		}
		if len(*val)+utf8.RuneLen(r) <= f.fields[f.index].limit {
			*val += string(r)
		}
	}
	if inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) {
		mx, my := ebiten.CursorPosition()
		for i := range f.fields {
			if f.fields[i].box.contains(mx, my) {
				f.index = i
				return
			}
		}
	}
}

func repeatingKey(k ebiten.Key) bool {
	d := inpututil.KeyPressDuration(k)
	return d > 25 && d%3 == 0
}

func (u *uiApp) Update() error {
	n := u.node
	select {
	case addr := <-u.servers:
		n.server = addr
		n.nextPoll = time.Time{}
	default:
	}

	for {
		select {
		case x := <-n.in:
			n.now = time.Now()
			n.input(x)
		default:
			goto drained
		}
	}
drained:
	n.timers(time.Now())
	if n.quit {
		return ebiten.Termination
	}

	if ebiten.IsWindowBeingClosed() || (u.form == nil && inpututil.IsKeyJustPressed(ebiten.KeyQ)) {
		if n.key.name != "" {
			if n.leaving == nil {
				x5Food = false
				n.leave()
			}
			u.quitting = true
			if n.leaving == nil {
				return ebiten.Termination
			}
			return nil
		}
		return ebiten.Termination
	}
	if u.quitting {
		if n.leaving == nil {
			return ebiten.Termination
		}
		return nil
	}

	if inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) {
		mx, my := ebiten.CursorPosition()
		for _, b := range u.buttons {
			if b.box.contains(mx, my) && b.action != nil {
				b.action()
				return nil
			}
		}
	}

	if u.form != nil {
		u.handleFormInput()
		return nil
	}

	if n.g != nil {
		switch {
		case inpututil.IsKeyJustPressed(ebiten.KeyW), inpututil.IsKeyJustPressed(ebiten.KeyArrowUp):
			u.moveDir(p.Direction_UP)
		case inpututil.IsKeyJustPressed(ebiten.KeyS), inpututil.IsKeyJustPressed(ebiten.KeyArrowDown):
			u.moveDir(p.Direction_DOWN)
		case inpututil.IsKeyJustPressed(ebiten.KeyA), inpututil.IsKeyJustPressed(ebiten.KeyArrowLeft):
			u.moveDir(p.Direction_LEFT)
		case inpututil.IsKeyJustPressed(ebiten.KeyD), inpututil.IsKeyJustPressed(ebiten.KeyArrowRight):
			u.moveDir(p.Direction_RIGHT)
		case inpututil.IsKeyJustPressed(ebiten.KeyF):
			if n.isMaster() {
				cheatID = n.self
				x5Food = !x5Food
			}
		case inpututil.IsKeyJustPressed(ebiten.KeyV):
			n.toggle()
		case inpututil.IsKeyJustPressed(ebiten.KeyX), inpututil.IsKeyJustPressed(ebiten.KeyEscape):
			x5Food = false
			n.leave()
		case inpututil.IsKeyJustPressed(ebiten.KeyR):
			if n.isMaster() && n.leaving == nil && n.server.IsValid() {
				n.announce(n.server)
				n.message = "Приглашение робота отправлено"
			}
		}
		return nil
	}

	if n.key.name != "" {
		if inpututil.IsKeyJustPressed(ebiten.KeyEscape) || inpututil.IsKeyJustPressed(ebiten.KeyX) {
			n.leave()
		}
		return nil
	}

	list := n.games()
	idx := u.selection(list)

	if inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) {
		mx, my := ebiten.CursorPosition()
		for i, box := range u.rowBoxes {
			if i < len(list) && box.contains(mx, my) {
				u.selected = list[i].key
				idx = i
				break
			}
		}
	}

	switch {
	case inpututil.IsKeyJustPressed(ebiten.KeyN):
		u.openForm('n', listing{})
	case inpututil.IsKeyJustPressed(ebiten.KeyC):
		u.openForm('c', listing{})
	case inpututil.IsKeyJustPressed(ebiten.KeyArrowUp), inpututil.IsKeyJustPressed(ebiten.KeyW):
		if idx > 0 {
			u.selected = list[idx-1].key
		}
	case inpututil.IsKeyJustPressed(ebiten.KeyArrowDown), inpututil.IsKeyJustPressed(ebiten.KeyS):
		if idx >= 0 && idx+1 < len(list) {
			u.selected = list[idx+1].key
		}
	case inpututil.IsKeyJustPressed(ebiten.KeyEnter), inpututil.IsKeyJustPressed(ebiten.KeyJ):
		u.tryJoinSelected(list, idx, 'j')
	case inpututil.IsKeyJustPressed(ebiten.KeyV):
		u.tryJoinSelected(list, idx, 'v')
	}
	return nil
}

func (u *uiApp) tryJoinSelected(list []listing, idx int, kind rune) {
	if idx < 0 || idx >= len(list) {
		return
	}
	if kind != 'v' && !list[idx].info.GetCanJoin() {
		u.node.message = "Мест для игры нет. Нажмите «Наблюдать» (V)"
		return
	}
	if len(list[idx].info.Players.GetPlayers()) >= 6 {
		u.node.message = "Сессия заполнена (6/6)"
		return
	}
	u.openForm(kind, list[idx])
}

func (u *uiApp) Draw(screen *ebiten.Image) {
	screen.Fill(colBg)
	u.buttons = u.buttons[:0]
	u.rowBoxes = u.rowBoxes[:0]

	n := u.node
	switch {
	case n.g != nil:
		u.drawGame(screen)
	case n.key.name != "":
		u.drawConnecting(screen)
	default:
		u.drawLobby(screen)
	}

	if u.form != nil {
		u.drawFormModal(screen)
	}

	if n.message != "" {
		bar := rect{pad, winH - 42, winW - pad*2, 28}
		drawBox(screen, bar, color.RGBA{55, 32, 38, 255}, colDanger)
		u.drawText(screen, n.message, bar.x+12, bar.y+6, u.fontSm, colText)
	}
}

func (u *uiApp) drawLobby(screen *ebiten.Image) {
	n := u.node
	list := n.games()
	sel := u.selection(list)

	u.drawText(screen, "ЗМЕЙКА ПО СЕТИ", pad, pad, u.fontLg, colText)
	srvStatus := "Сервер курса: поиск…"
	if n.server.IsValid() {
		srvStatus = "Сервер курса: " + n.server.String()
	}
	u.drawText(screen, srvStatus, pad, pad+32, u.fontSm, colMuted)

	bx := float32(winW - pad)
	addBtn := func(label string, w float32, accent bool, fn func()) {
		bx -= w
		u.addButton(screen, rect{bx, pad, w, 36}, label, accent, false, fn)
		bx -= 10
	}
	addBtn("Создать на сервере [C]", 205, false, func() { u.openForm('c', listing{}) })
	addBtn("Новая игра [N]", 155, true, func() { u.openForm('n', listing{}) })
	if sel >= 0 {
		addBtn("Наблюдать [V]", 145, false, func() { u.tryJoinSelected(list, sel, 'v') })
		addBtn("Играть [Enter]", 145, true, func() { u.tryJoinSelected(list, sel, 'j') })
	}

	panel := rect{pad, 76, winW - pad*2, winH - 130}
	drawBox(screen, panel, colPanel, colBorder)

	u.drawText(screen, "ИГРА", panel.x+16, panel.y+12, u.fontSm, colMuted)
	u.drawText(screen, "ИСТОЧНИК", panel.x+320, panel.y+12, u.fontSm, colMuted)
	u.drawText(screen, "АДРЕС ХОСТА", panel.x+470, panel.y+12, u.fontSm, colMuted)
	u.drawText(screen, "ПОЛЕ", panel.x+690, panel.y+12, u.fontSm, colMuted)
	u.drawText(screen, "ИГРОКИ", panel.x+800, panel.y+12, u.fontSm, colMuted)
	u.drawText(screen, "СТАТУС", panel.x+910, panel.y+12, u.fontSm, colMuted)

	if len(list) == 0 {
		u.drawText(screen, "Поиск активных игр в локальной сети (multicast) и на сервере курса…", panel.x+16, panel.y+56, u.fontMd, colMuted)
		return
	}

	y := panel.y + 40
	for i, entry := range list {
		if y+46 > panel.y+panel.h-8 {
			break
		}
		row := rect{panel.x + 10, y, panel.w - 20, 42}
		u.rowBoxes = append(u.rowBoxes, row)
		bg := colCard
		border := colBorder
		if i == sel {
			bg = colCardSel
			border = colAccent
		}
		drawBox(screen, row, bg, border)

		source := "LAN"
		if entry.internet {
			source = "Сервер"
			if entry.lan {
				source = "LAN + сервер"
			}
		}
		info := entry.info
		statusStr := "Открыта"
		statusCol := colAccent
		if !info.GetCanJoin() {
			statusStr = "Только просмотр"
			statusCol = colMuted
		}

		u.drawText(screen, entry.key.name, row.x+10, row.y+11, u.fontMd, colText)
		u.drawText(screen, source, row.x+310, row.y+12, u.fontSm, colText)
		u.drawText(screen, entry.key.addr.String(), row.x+460, row.y+12, u.fontSm, colMuted)
		u.drawText(screen, fmt.Sprintf("%d×%d", info.Config.GetWidth(), info.Config.GetHeight()), row.x+680, row.y+12, u.fontSm, colText)
		u.drawText(screen, fmt.Sprintf("%d / 6", len(info.Players.GetPlayers())), row.x+790, row.y+12, u.fontSm, colText)
		u.drawText(screen, statusStr, row.x+900, row.y+12, u.fontSm, statusCol)
		y += 48
	}
}

func (u *uiApp) drawConnecting(screen *ebiten.Image) {
	box := rect{winW/2 - 220, winH/2 - 80, 440, 160}
	drawBox(screen, box, colPanel, colBorder)
	u.drawText(screen, "Сессия: "+u.node.key.name, box.x+20, box.y+22, u.fontLg, colText)
	u.drawText(screen, "Ожидание ответа от ведущего…", box.x+20, box.y+62, u.fontMd, colMuted)
	u.addButton(screen, rect{box.x + 20, box.y + 104, 180, 36}, "Отмена [Esc]", false, true, func() {
		u.node.leave()
	})
}

func (u *uiApp) drawGame(screen *ebiten.Image) {
	n := u.node
	g := n.g
	w, h := g.size()

	boardBox := rect{pad, pad, winW - sidebarW - pad*3, winH - pad*2}
	if n.message != "" {
		boardBox.h -= 38
	}
	drawBox(screen, boardBox, colPanel, colBorder)

	innerW := boardBox.w - 16
	innerH := boardBox.h - 16
	cellSize := int(min(innerW/float32(w), innerH/float32(h)))
	if cellSize < 16 {
		cellSize = 16
	}
	if cellSize > 38 {
		cellSize = 38
	}

	vw := min(w, max(1, int(innerW)/cellSize))
	vh := min(h, max(1, int(innerH)/cellSize))

	watching := g.player(n.self).GetStatus() == viewing
	if u.cameraName != n.key.name || u.cameraID != n.self || watching != u.watching {
		u.camera = cell{(w - 1) / 2, (h - 1) / 2}
		u.cameraName, u.cameraID, u.watching = n.key.name, n.self, watching
	}
	center := u.camera
	for _, s := range g.snakes {
		if s.id == n.self {
			center = s.body[0]
			break
		}
	}
	left := min(max(0, center.x-vw/2), w-vw)
	top := min(max(0, center.y-vh/2), h-vh)

	gridW := float32(vw * cellSize)
	gridH := float32(vh * cellSize)
	ox := boardBox.x + (boardBox.w-gridW)/2
	oy := boardBox.y + (boardBox.h-gridH)/2

	for y := 0; y < vh; y++ {
		for x := 0; x < vw; x++ {
			c := colGridA
			if ((x + left) + (y + top))%2 == 0 {
				c = colGridB
			}
			vector.DrawFilledRect(screen, ox+float32(x*cellSize), oy+float32(y*cellSize), float32(cellSize), float32(cellSize), c, false)
		}
	}

	for food := range g.foods {
		vx, vy := food.x-left, food.y-top
		if vx >= 0 && vx < vw && vy >= 0 && vy < vh {
			cx := ox + float32(vx*cellSize) + float32(cellSize)/2
			cy := oy + float32(vy*cellSize) + float32(cellSize)/2
			vector.DrawFilledCircle(screen, cx, cy, float32(cellSize)*0.34, colFood, true)
		}
	}

	colors := map[int32]color.RGBA{}
	for _, pl := range g.players {
		idx := int(pl.GetId()-1) % len(snakePalette)
		if idx < 0 {
			idx += len(snakePalette)
		}
		colors[pl.GetId()] = snakePalette[idx]
	}

	for _, s := range g.snakes {
		base := colors[s.id]
		bodyCol := color.RGBA{uint8(float32(base.R) * 0.78), uint8(float32(base.G) * 0.78), uint8(float32(base.B) * 0.78), 255}
		for i := len(s.body) - 1; i >= 0; i-- {
			seg := s.body[i]
			vx, vy := seg.x-left, seg.y-top
			if vx < 0 || vx >= vw || vy < 0 || vy >= vh {
				continue
			}
			px := ox + float32(vx*cellSize)
			py := oy + float32(vy*cellSize)
			inset := float32(2)
			clr := bodyCol
			if i == 0 {
				inset = 1
				clr = base
			}
			vector.DrawFilledRect(screen, px+inset, py+inset, float32(cellSize)-inset*2, float32(cellSize)-inset*2, clr, false)

			if i == 0 && cellSize >= 14 {
				u.drawEyes(screen, px, py, float32(cellSize), s.dir)
			}
		}
	}

	vector.StrokeRect(screen, ox, oy, gridW, gridH, 1.5, colBorder, false)

	side := rect{winW - sidebarW - pad, pad, sidebarW, boardBox.h}
	drawBox(screen, side, colPanel, colBorder)

	sy := side.y + 16
	u.drawText(screen, n.key.name, side.x+16, sy, u.fontLg, colText)
	sy += 30
	u.drawText(screen, fmt.Sprintf("Поле: %d×%d   Еда: %d / %d", w, h, len(g.foods), g.target()), side.x+16, sy, u.fontSm, colMuted)
	sy += 24
	if vw < w || vh < h {
		u.drawText(screen, fmt.Sprintf("Камера: %d–%d × %d–%d", left+1, left+vw, top+1, top+vh), side.x+16, sy, u.fontSm, colMuted)
		sy += 22
	}

	sy += 6
	u.drawText(screen, "ИГРОКИ", side.x+16, sy, u.fontSm, colMuted)
	sy += 22

	players := append([]*p.GamePlayer(nil), g.players...)
	sort.Slice(players, func(i, j int) bool {
		if players[i].GetScore() != players[j].GetScore() {
			return players[i].GetScore() > players[j].GetScore()
		}
		return players[i].GetId() < players[j].GetId()
	})

	for _, pl := range players {
		card := rect{side.x + 12, sy, side.w - 24, 48}
		bg := colCard
		border := colBorder
		if pl.GetId() == n.self {
			bg = colCardSel
			border = colAccent
		}
		drawBox(screen, card, bg, border)

		swatch := colors[pl.GetId()]
		vector.DrawFilledRect(screen, card.x+10, card.y+12, 10, 24, swatch, false)

		title := pl.GetName()
		if pl.GetId() == n.self {
			title += " (Вы)"
		}
		u.drawText(screen, title, card.x+28, card.y+7, u.fontMd, colText)
		u.drawText(screen, fmt.Sprintf("%d", pl.GetScore()), card.x+card.w-48, card.y+7, u.fontMd, colAccent)

		roleStr := fmt.Sprintf("%s • %s", pl.GetRole().String(), pl.GetStatus().String())
		u.drawText(screen, roleStr, card.x+28, card.y+27, u.fontSm, colMuted)
		sy += 54
	}

	by := side.y + side.h - 48
	u.addButton(screen, rect{side.x + 12, by, side.w - 24, 36}, "Выйти в меню [X]", false, true, func() {
		x5Food = false
		n.leave()
	})
	by -= 44

	toggleLabel := "Перейти в наблюдение [V]"
	if watching {
		toggleLabel = "Вернуться в игру [V]"
	}
	u.addButton(screen, rect{side.x + 12, by, side.w - 24, 36}, toggleLabel, watching, false, func() {
		n.toggle()
	})
	by -= 44

	if n.isMaster() {
		bonusLabel := "Еда x5: ВЫКЛ [F]"
		if x5Food {
			bonusLabel = "Еда x5: ВКЛ [F]"
		}
		u.addButton(screen, rect{side.x + 12, by, side.w - 24, 36}, bonusLabel, x5Food, false, func() {
			cheatID = n.self
			x5Food = !x5Food
		})
		by -= 44

		u.addButton(screen, rect{side.x + 12, by, side.w - 24, 36}, "Пригласить робота [R]", false, false, func() {
			if n.leaving == nil && n.server.IsValid() {
				n.announce(n.server)
				n.message = "Приглашение робота отправлено"
			} else {
				n.message = "Сервер курса недоступен"
			}
		})
	}
}

func (u *uiApp) drawEyes(screen *ebiten.Image, px, py, sz float32, dir p.Direction) {
	r := max(1.5, sz*0.09)
	var e1, e2 [2]float32
	switch dir {
	case p.Direction_UP:
		e1 = [2]float32{px + sz*0.3, py + sz*0.28}
		e2 = [2]float32{px + sz*0.7, py + sz*0.28}
	case p.Direction_DOWN:
		e1 = [2]float32{px + sz*0.3, py + sz*0.72}
		e2 = [2]float32{px + sz*0.7, py + sz*0.72}
	case p.Direction_LEFT:
		e1 = [2]float32{px + sz*0.28, py + sz*0.3}
		e2 = [2]float32{px + sz*0.28, py + sz*0.7}
	default:
		e1 = [2]float32{px + sz*0.72, py + sz*0.3}
		e2 = [2]float32{px + sz*0.72, py + sz*0.7}
	}
	vector.DrawFilledCircle(screen, e1[0], e1[1], r, color.White, true)
	vector.DrawFilledCircle(screen, e2[0], e2[1], r, color.White, true)
}

func (u *uiApp) drawFormModal(screen *ebiten.Image) {
	vector.DrawFilledRect(screen, 0, 0, winW, winH, color.RGBA{0, 0, 0, 165}, false)
	f := u.form
	h := float32(140 + len(f.fields)*56)
	box := rect{winW/2 - 240, winH/2 - h/2, 480, h}
	drawBox(screen, box, colPanel, colAccent)

	title := "Присоединиться: " + f.entry.key.name
	if f.kind == 'n' {
		title = "Новая локальная игра"
	} else if f.kind == 'c' {
		title = "Новая игра на сервере курса"
	}
	u.drawText(screen, title, box.x+20, box.y+18, u.fontLg, colText)

	y := box.y + 58
	for i := range f.fields {
		fld := &f.fields[i]
		u.drawText(screen, fld.label, box.x+20, y, u.fontSm, colMuted)
		inputBox := rect{box.x + 20, y + 18, box.w - 40, 30}
		fld.box = inputBox
		border := colBorder
		if i == f.index {
			border = colAccent
		}
		drawBox(screen, inputBox, colBg, border)
		shown := fld.value
		if i == f.index {
			shown += "|"
		}
		u.drawText(screen, shown, inputBox.x+10, inputBox.y+6, u.fontMd, colText)
		y += 56
	}

	btnY := box.y + box.h - 52
	u.addButton(screen, rect{box.x + 20, btnY, 210, 36}, "Подтвердить [Enter]", true, false, u.submit)
	u.addButton(screen, rect{box.x + box.w - 230, btnY, 210, 36}, "Отмена [Esc]", false, false, func() {
		u.form = nil
		u.node.message = ""
	})
}

func (u *uiApp) addButton(screen *ebiten.Image, box rect, label string, accent, danger bool, fn func()) {
	mx, my := ebiten.CursorPosition()
	hover := box.contains(mx, my)
	bg := colBtn
	border := colBorder
	switch {
	case accent:
		bg = colAccentDim
		border = colAccent
		if hover {
			bg = colAccent
		}
	case danger:
		bg = color.RGBA{110, 36, 42, 255}
		border = colDanger
		if hover {
			bg = colDanger
		}
	default:
		if hover {
			bg = colBtnHover
		}
	}
	drawBox(screen, box, bg, border)
	tw, th := text.Measure(label, u.fontSm, 0)
	u.drawText(screen, label, box.x+(box.w-float32(tw))/2, box.y+(box.h-float32(th))/2, u.fontSm, colText)
	u.buttons = append(u.buttons, button{box: box, label: label, accent: accent, danger: danger, action: fn})
}

func (u *uiApp) drawText(screen *ebiten.Image, s string, x, y float32, face *text.GoTextFace, clr color.Color) {
	op := &text.DrawOptions{}
	op.GeoM.Translate(float64(x), float64(y))
	op.ColorScale.ScaleWithColor(clr)
	text.Draw(screen, s, face, op)
}

func drawBox(screen *ebiten.Image, r rect, fill, border color.Color) {
	vector.DrawFilledRect(screen, r.x, r.y, r.w, r.h, fill, false)
	vector.StrokeRect(screen, r.x, r.y, r.w, r.h, 1.5, border, false)
}