package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"
)

type avatarHalf [avatarWidth]color.NRGBA

type chatAvatar struct {
	photo  image.Image
	halves [4]avatarHalf
}

type avatarsLoaded struct {
	avatars map[int]chatAvatar
	err     error
}

// A name row holds one avatar center. A gap holds the edges of up to two avatars.
type avatarStrip struct{ above, center, below int }

func (s avatarStrip) key() string {
	return fmt.Sprintf("avatar:%d:%d:%d", s.above, s.center, s.below)
}

type avatarRender struct {
	size   image.Point
	strips map[avatarStrip]string
}

func (m *ui) chatAvatarStrip(row int) avatarStrip {
	idAt := func(row int) int {
		if i := m.chatNameIndexAt(row); i >= 0 {
			return m.chats[i].ID
		}
		return 0
	}
	if id := idAt(row); id != 0 {
		return avatarStrip{center: id}
	}
	return avatarStrip{above: idAt(row - 1), below: idAt(row + 1)}
}

func (m *ui) resizeAvatars() {
	if !m.g.supported {
		return
	}
	// Match the cell aspect ratio so Kitty does not add padding at each seam.
	size := image.Pt(56, 32)
	if ws, err := unix.IoctlGetWinsize(int(m.g.tty.Fd()), unix.TIOCGWINSZ); err == nil &&
		ws.Col > 0 && ws.Row > 0 && ws.Xpixel >= ws.Col && ws.Ypixel >= ws.Row {
		size = image.Pt(avatarWidth*int(ws.Xpixel/ws.Col), int(ws.Ypixel/ws.Row))
	}
	if m.avatarRender.size != size {
		for strip := range m.avatarRender.strips {
			m.g.forget(strip.key())
		}
		m.avatarRender = avatarRender{size: size, strips: make(map[avatarStrip]string)}
	}
}

func (m *ui) placeAvatarStrips(top, height int) {
	r := &m.avatarRender
	if r.strips == nil || len(m.avatars) == 0 {
		return
	}
	visible := make(map[avatarStrip]bool)
	for row := top; row < min(top+height, m.chatListRows()); row++ {
		strip := m.chatAvatarStrip(row)
		visible[strip] = true
		if _, ok := r.strips[strip]; ok {
			continue
		}
		above, aboveReady := m.avatars[strip.above]
		below, belowReady := m.avatars[strip.below]
		center := m.avatars[strip.center]
		if strip == (avatarStrip{}) || (strip.center != 0 && center.photo == nil) {
			continue // Initials use terminal text. Draw the edges with the same spacing as photos.
		}
		if (strip.above != 0 && !aboveReady) || (strip.below != 0 && !belowReady) {
			continue // Do not cache a mixed strip until both lookups finish.
		}
		im := image.NewRGBA(image.Rectangle{Max: r.size})
		h := r.size.Y
		paintAvatar(im, -h-h/2, strip.above, above.photo)
		paintAvatar(im, -h/2, strip.center, center.photo)
		paintAvatar(im, h-h/2, strip.below, below.photo)
		var buf bytes.Buffer
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := encoder.Encode(&buf, im); err == nil {
			if rows, err := m.g.place(strip.key(), buf.Bytes(), avatarWidth, 1); err == nil {
				r.strips[strip] = rows[0]
				continue
			}
		}
		r.strips[strip] = "" // Use the text fallback if placement fails.
	}
	// Reordering chats creates new gap pairs. Keep a bounded set for scrolling back.
	if len(r.strips) > max(128, 2*height) {
		for strip := range r.strips {
			if !visible[strip] {
				m.g.forget(strip.key())
				delete(r.strips, strip)
			}
		}
	}
}

// top is the start of a two-row avatar box relative to the one-row strip.
func paintAvatar(dst *image.RGBA, top, id int, photo image.Image) {
	if id == 0 {
		return // Transparent at section boundaries.
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	d := min(w, 2*h-max(1, h/8))
	x, y := (w-d)/2, top+(2*h-d)/2
	if photo == nil {
		box := image.Rect(0, y, w, y+d)
		draw.Draw(dst, box, image.NewUniform(avatarColor(id)), image.Point{}, draw.Src)
		return
	}
	src := photo.Bounds()
	for dy := max(0, y); dy < min(h, y+d); dy++ {
		for dx := x; dx < x+d; dx++ {
			sx := src.Min.X + (2*(dx-x)+1)*src.Dx()/(2*d)
			sy := src.Min.Y + (2*(dy-y)+1)*src.Dy()/(2*d)
			dst.Set(dx, dy, photo.At(sx, sy))
		}
	}
}

func prepareAvatar(photo image.Image) (a chatAvatar) {
	a.photo = photo
	if photo == nil {
		return a
	}
	bounds := photo.Bounds()
	for row := range a.halves {
		for col := range avatarWidth {
			x := bounds.Min.X + (2*col+1)*bounds.Dx()/(2*avatarWidth)
			y := bounds.Min.Y + (2*row+1)*bounds.Dy()/(2*len(a.halves))
			a.halves[row][col] = color.NRGBAModel.Convert(photo.At(x, y)).(color.NRGBA)
		}
	}
	return a
}

func avatarColor(id int) color.NRGBA {
	colors := [...]color.NRGBA{
		{R: 93, G: 69, B: 139, A: 255}, {R: 43, G: 93, B: 128, A: 255}, {R: 57, G: 105, B: 89, A: 255},
		{R: 148, G: 66, B: 95, A: 255}, {R: 133, G: 86, B: 62, A: 255}, {R: 77, G: 85, B: 139, A: 255},
	}
	return colors[uint(id)%uint(len(colors))]
}

func (m *ui) avatarCenter(c chat) string {
	if row := m.avatarRender.strips[avatarStrip{center: c.ID}]; row != "" {
		return row
	}
	if a := m.avatars[c.ID]; a.photo != nil {
		return avatarBlocks(a.halves[1], a.halves[2])
	}
	words := strings.Fields(chatName(c))
	initials := "?"
	if len(words) > 0 {
		initials = avatarInitial(words[0])
	}
	if len(words) > 1 {
		initials += avatarInitial(words[len(words)-1])
	}
	initials = ansi.Truncate(initials, avatarWidth, "")
	left := (avatarWidth - ansi.StringWidth(initials)) / 2
	bg := avatarColor(c.ID)
	return fmt.Sprintf("\x1b[48;2;%d;%d;%dm\x1b[38;2;255;255;255;1m%s%s\x1b[22;39;49m",
		bg.R, bg.G, bg.B, strings.Repeat(" ", left), pad(initials, avatarWidth-left))
}

func avatarInitial(word string) string {
	word = strings.TrimLeftFunc(word, unicode.IsPunct)
	initial, _, width, _ := uniseg.FirstGraphemeClusterInString(word, -1)
	if width == 0 {
		return "?"
	}
	return strings.ToUpper(initial)
}

func (m *ui) avatarGap(absolute int) string {
	strip := m.chatAvatarStrip(absolute)
	if strip == (avatarStrip{}) {
		return ""
	}
	if row := m.avatarRender.strips[strip]; row != "" {
		return row
	}
	return avatarBlocks(m.avatarEdge(strip.above, 3), m.avatarEdge(strip.below, 0))
}

func (m *ui) avatarEdge(id, row int) (edge avatarHalf) {
	if id != 0 {
		if a := m.avatars[id]; a.photo != nil {
			return a.halves[row]
		}
		c := avatarColor(id)
		for i := range edge {
			edge[i] = c
		}
	}
	return edge
}

func avatarBlocks(upper, lower avatarHalf) string {
	var out strings.Builder
	for col, a := range upper {
		b := lower[col]
		switch {
		case a.A < 128 && b.A < 128:
			out.WriteByte(' ')
		case a.A < 128:
			fmt.Fprintf(&out, "\x1b[38;2;%d;%d;%dm▄", b.R, b.G, b.B)
		case b.A < 128:
			fmt.Fprintf(&out, "\x1b[38;2;%d;%d;%dm▀", a.R, a.G, a.B)
		default:
			fmt.Fprintf(&out, "\x1b[38;2;%d;%d;%d;48;2;%d;%d;%dm▀\x1b[49m", a.R, a.G, a.B, b.R, b.G, b.B)
		}
	}
	out.WriteString("\x1b[39m")
	return out.String()
}
