//go:build windows

package main

import (
	"math"
	"strings"
	"syscall"
	"unsafe"
)

// Drawing for the settings window's Windows 11 look: the palette, fonts, and
// small helpers over GDI (fills, text) and GDI+ (anti-aliased rounded shapes).
// GDI+ ships with Windows, so this stays a stdlib-only build.

var (
	gdiplus = syscall.NewLazyDLL("gdiplus.dll")

	pGdiplusStartup         = gdiplus.NewProc("GdiplusStartup")
	pGdipCreateFromHDC      = gdiplus.NewProc("GdipCreateFromHDC")
	pGdipDeleteGraphics     = gdiplus.NewProc("GdipDeleteGraphics")
	pGdipSetSmoothingMode   = gdiplus.NewProc("GdipSetSmoothingMode")
	pGdipSetPixelOffsetMode = gdiplus.NewProc("GdipSetPixelOffsetMode")
	pGdipCreateSolidFill    = gdiplus.NewProc("GdipCreateSolidFill")
	pGdipDeleteBrush        = gdiplus.NewProc("GdipDeleteBrush")
	pGdipCreatePen1         = gdiplus.NewProc("GdipCreatePen1")
	pGdipDeletePen          = gdiplus.NewProc("GdipDeletePen")
	pGdipCreatePath         = gdiplus.NewProc("GdipCreatePath")
	pGdipDeletePath         = gdiplus.NewProc("GdipDeletePath")
	pGdipAddPathArc         = gdiplus.NewProc("GdipAddPathArc")
	pGdipClosePathFigure    = gdiplus.NewProc("GdipClosePathFigure")
	pGdipFillPath           = gdiplus.NewProc("GdipFillPath")
	pGdipDrawPath           = gdiplus.NewProc("GdipDrawPath")
	pGdipFillEllipse        = gdiplus.NewProc("GdipFillEllipse")

	pCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	pCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	pSelectObject           = gdi32.NewProc("SelectObject")
	pBitBlt                 = gdi32.NewProc("BitBlt")
	pDeleteDC               = gdi32.NewProc("DeleteDC")
	pSetBkMode              = gdi32.NewProc("SetBkMode")
	pGetTextFaceW           = gdi32.NewProc("GetTextFaceW")
	pDrawTextW              = user32.NewProc("DrawTextW")
	pGetClientRect          = user32.NewProc("GetClientRect")
	pDwmSetWindowAttribute  = syscall.NewLazyDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
)

const (
	srcCopy           = 0x00CC0020
	bkTransparent     = 1
	dtCenter          = 0x0001
	dtVCenter         = 0x0004
	dtWordBreak       = 0x0010
	dtSingleLine      = 0x0020
	dtNoPrefix        = 0x0800
	dtEndEllipsis     = 0x8000
	dtRight           = 0x0002
	dwmwaCaptionColor = 35 // Windows 11: colour of the title bar
)

// rgb is a colour as 0xRRGGBB.
type rgb uint32

// The palette in use, set by applyPalette (theme.go) from lightPalette or
// darkPalette. Windows 11 colours, with its default blue accent.
var (
	colBg           rgb // window
	colCard         rgb // setting cards, status card
	colCardBorder   rgb
	colNavSel       rgb // selected page in the list
	colText         rgb
	colText2        rgb // descriptions
	colAccent       rgb
	colAccentDown   rgb
	colOnAccent     rgb // text and switch knob on the accent colour
	colField        rgb // text boxes and lists
	colFieldLine    rgb // bottom edge of a text box
	colButton       rgb
	colButtonDown   rgb
	colButtonBorder rgb
	colSwitchOff    rgb // border and knob of a switch that is off
	colError        rgb
	colGood         rgb
	colWarn         rgb
	colIdle         rgb
	colRecording    rgb // shortcut box while it records
)

// ref is the colour as a GDI COLORREF (0x00BBGGRR).
func (c rgb) ref() uintptr { return uintptr(c&0xFF)<<16 | uintptr(c&0xFF00) | uintptr(c>>16&0xFF) }

// argb is the colour as an opaque GDI+ ARGB.
func (c rgb) argb() uintptr { return 0xFF000000 | uintptr(c) }

// Solid GDI brushes, made once per colour and kept for the life of the process.
var brushes = map[rgb]uintptr{}

func brushOf(c rgb) uintptr {
	if b, ok := brushes[c]; ok {
		return b
	}
	b, _, _ := pCreateSolidBrush.Call(c.ref())
	brushes[c] = b
	return b
}

func fillRect(hdc uintptr, r rect, c rgb) {
	pFillRect.Call(hdc, uintptr(unsafe.Pointer(&r)), brushOf(c))
}

// drawText draws text in r with a GDI font. Call it after the GDI+ canvas on
// the same DC is closed.
func drawText(hdc uintptr, text string, font uintptr, c rgb, r rect, flags uintptr) {
	old, _, _ := pSelectObject.Call(hdc, font)
	pSetTextColor.Call(hdc, c.ref())
	pSetBkMode.Call(hdc, bkTransparent)
	pDrawTextW.Call(hdc, uintptr(unsafe.Pointer(utf16(text))), ^uintptr(0), uintptr(unsafe.Pointer(&r)), flags|dtNoPrefix)
	pSelectObject.Call(hdc, old)
}

// pickFace returns the first font face that is installed. Windows 11 has the
// Segoe UI Variable and Segoe Fluent Icons faces; Windows 10 falls back to
// Segoe UI and Segoe MDL2 Assets.
func pickFace(faces ...string) string {
	dc, _, _ := pGetDC.Call(0)
	defer pReleaseDC.Call(0, dc)
	for _, face := range faces {
		f, _, _ := pCreateFontW.Call(^uintptr(13), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0,
			uintptr(unsafe.Pointer(utf16(face))))
		old, _, _ := pSelectObject.Call(dc, f)
		var buf [64]uint16
		pGetTextFaceW.Call(dc, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
		pSelectObject.Call(dc, old)
		pDeleteObject.Call(f)
		if strings.EqualFold(syscall.UTF16ToString(buf[:]), face) {
			return face
		}
	}
	return faces[len(faces)-1]
}

// makeFont creates a font px pixels tall (at 96 DPI) for the screen's DPI.
func makeFont(face string, px, weight int) uintptr {
	f, _, _ := pCreateFontW.Call(uintptr(-int32(px*settingsRes.dpi/96)), 0, 0, 0, uintptr(weight),
		0, 0, 0, 1 /* DEFAULT_CHARSET */, 0, 0, 5 /* CLEARTYPE_QUALITY */, 0,
		uintptr(unsafe.Pointer(utf16(face))))
	return f
}

// ---------------------------------------------------------------- GDI+

var gdipReady bool

func startGdiplus() {
	input := struct {
		Version        uint32
		DebugCallback  uintptr
		SuppressThread int32
		SuppressCodecs int32
	}{Version: 1}
	var token uintptr
	r, _, _ := pGdiplusStartup.Call(uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&input)), 0)
	gdipReady = r == 0
}

// f32 passes a float to GDI+. Windows x64 takes the first float arguments in
// XMM registers; Go's syscall copies every argument there as well, so the
// float's bits in an integer slot arrive intact.
func f32(v float64) uintptr { return uintptr(math.Float32bits(float32(v))) }

// canvas draws anti-aliased shapes on a DC. Close it before drawing text with
// GDI on the same DC. Without GDI+ the shapes are skipped and only text and
// plain fills show.
type canvas struct{ g uintptr }

func newCanvas(hdc uintptr) *canvas {
	c := &canvas{}
	if !gdipReady {
		return c
	}
	pGdipCreateFromHDC.Call(hdc, uintptr(unsafe.Pointer(&c.g)))
	if c.g != 0 {
		pGdipSetSmoothingMode.Call(c.g, 4)   // anti-alias
		pGdipSetPixelOffsetMode.Call(c.g, 4) // half: edges land on pixel boundaries
	}
	return c
}

func (c *canvas) close() {
	if c.g != 0 {
		pGdipDeleteGraphics.Call(c.g)
		c.g = 0
	}
}

func (c *canvas) roundPath(x, y, w, h, r float64) uintptr {
	var path uintptr
	pGdipCreatePath.Call(0, uintptr(unsafe.Pointer(&path)))
	r = math.Max(0.5, math.Min(r, math.Min(w, h)/2))
	d := 2 * r
	pGdipAddPathArc.Call(path, f32(x), f32(y), f32(d), f32(d), f32(180), f32(90))
	pGdipAddPathArc.Call(path, f32(x+w-d), f32(y), f32(d), f32(d), f32(270), f32(90))
	pGdipAddPathArc.Call(path, f32(x+w-d), f32(y+h-d), f32(d), f32(d), f32(0), f32(90))
	pGdipAddPathArc.Call(path, f32(x), f32(y+h-d), f32(d), f32(d), f32(90), f32(90))
	pGdipClosePathFigure.Call(path)
	return path
}

// fillRound fills a rounded rectangle.
func (c *canvas) fillRound(x, y, w, h, r float64, col rgb) {
	if c.g == 0 {
		return
	}
	var brush uintptr
	pGdipCreateSolidFill.Call(col.argb(), uintptr(unsafe.Pointer(&brush)))
	path := c.roundPath(x, y, w, h, r)
	pGdipFillPath.Call(c.g, brush, path)
	pGdipDeletePath.Call(path)
	pGdipDeleteBrush.Call(brush)
}

// strokeRound outlines a rounded rectangle; the line is centred on its edge.
func (c *canvas) strokeRound(x, y, w, h, r, width float64, col rgb) {
	if c.g == 0 {
		return
	}
	var pen uintptr
	pGdipCreatePen1.Call(col.argb(), f32(width), 2 /* UnitPixel */, uintptr(unsafe.Pointer(&pen)))
	path := c.roundPath(x, y, w, h, r)
	pGdipDrawPath.Call(c.g, pen, path)
	pGdipDeletePath.Call(path)
	pGdipDeletePen.Call(pen)
}

// card fills a rounded rectangle with a 1-pixel border inside its edge.
func (c *canvas) card(x, y, w, h, r float64, fill, border rgb) {
	c.fillRound(x, y, w, h, r, border)
	c.fillRound(x+1, y+1, w-2, h-2, r-1, fill)
}

func (c *canvas) fillEllipse(x, y, w, h float64, col rgb) {
	if c.g == 0 {
		return
	}
	var brush uintptr
	pGdipCreateSolidFill.Call(col.argb(), uintptr(unsafe.Pointer(&brush)))
	pGdipFillEllipse.Call(c.g, brush, f32(x), f32(y), f32(w), f32(h))
	pGdipDeleteBrush.Call(brush)
}

// ---------------------------------------------------------------- owner draw

// drawItemStruct is DRAWITEMSTRUCT; measureItemStruct is MEASUREITEMSTRUCT.
type drawItemStruct struct {
	CtlType, CtlID, ItemID, ItemAction, ItemState uint32
	HwndItem, Hdc                                 uintptr
	RcItem                                        rect
	ItemData                                      uintptr
}

type measureItemStruct struct {
	CtlType, CtlID, ItemID, ItemWidth, ItemHeight uint32
	ItemData                                      uintptr
}

const (
	wmEraseBkgnd   = 0x0014
	wmDrawItem     = 0x002B
	wmMeasureItem  = 0x002C
	wmPrintClient  = 0x0318
	odtListBox     = 2
	odtButton      = 4
	odsSelected    = 0x0001
	odsFocus       = 0x0010
	odsNoFocusRect = 0x0200
	bsOwnerDraw    = 0xB
	lbsOwnerFixed  = 0x0010
	lbsHasStrings  = 0x0040
	wsClipChildren = 0x02000000
	emSetCueBanner = 0x1501
	enSetFocus     = 0x0100
)

// Kinds of owner-drawn buttons.
const (
	odButton  = iota // rounded button
	odAccent         // filled with the accent colour
	odToggle         // on/off switch
	odSegment        // one half of a two-way choice
	odChevron        // a picker's arrow (picker.go)
)

// odCtl is an owner-drawn button's kind, state and background.
type odCtl struct {
	kind int
	on   bool // switch on, or segment chosen
	bg   *rgb // what is behind it (colCard or colBg, so a theme change applies)
}

// Nav icons, Segoe Fluent Icons / Segoe MDL2 Assets code points, in
// settingsPages order.
var navIcons = [...]string{"", "", "", "", "", ""}

// drawItemBuffered draws an owner-draw item into an off-screen bitmap and
// copies it to the screen in one step. Drawn straight onto the screen, the
// background fill wipes the text for a moment, which shows as a flicker.
func (s *settingsWin) drawItemBuffered(di *drawItemStruct) {
	r := di.RcItem
	w, h := r.Right-r.Left, r.Bottom-r.Top
	if w <= 0 || h <= 0 {
		return
	}
	mem, _, _ := pCreateCompatibleDC.Call(di.Hdc)
	bmp, _, _ := pCreateCompatibleBitmap.Call(di.Hdc, uintptr(w), uintptr(h))
	if mem == 0 || bmp == 0 {
		if bmp != 0 {
			pDeleteObject.Call(bmp)
		}
		if mem != 0 {
			pDeleteDC.Call(mem)
		}
		s.drawItem(di) // no buffer: draw directly
		return
	}
	old, _, _ := pSelectObject.Call(mem, bmp)
	off := *di
	off.Hdc = mem
	off.RcItem = rect{Right: w, Bottom: h}
	s.drawItem(&off)
	pBitBlt.Call(di.Hdc, uintptr(r.Left), uintptr(r.Top), uintptr(w), uintptr(h), mem, 0, 0, srcCopy)
	pSelectObject.Call(mem, old)
	pDeleteObject.Call(bmp)
	pDeleteDC.Call(mem)
}

// drawItem paints an owner-drawn control: the page list or a button.
func (s *settingsWin) drawItem(di *drawItemStruct) {
	r := di.RcItem
	x, y := float64(r.Left), float64(r.Top)
	w, h := float64(r.Right-r.Left), float64(r.Bottom-r.Top)
	f := func(v int) float64 { return float64(s.px(v)) }
	focus := di.ItemState&odsFocus != 0 && di.ItemState&odsNoFocusRect == 0

	if di.CtlType == odtListBox {
		if int32(di.ItemID) < 0 || int(di.ItemID) >= len(settingsPages) {
			fillRect(di.Hdc, r, colBg)
			return
		}
		fillRect(di.Hdc, r, colBg)
		cv := newCanvas(di.Hdc)
		if di.ItemState&odsSelected != 0 {
			cv.fillRound(x+f(2), y+f(2), w-f(4), h-f(4), f(4), colNavSel)
			cv.fillRound(x+f(2), y+h/2-f(8), f(3), f(16), f(2), colAccent)
		}
		if focus {
			cv.strokeRound(x+f(2), y+f(2), w-f(4), h-f(4), f(4), f(2), colText)
		}
		cv.close()
		ir := rect{Left: r.Left + int32(s.px(14)), Top: r.Top, Right: r.Left + int32(s.px(38)), Bottom: r.Bottom}
		drawText(di.Hdc, navIcons[di.ItemID], settingsRes.icon, colText, ir, dtCenter|dtVCenter|dtSingleLine)
		tr := rect{Left: r.Left + int32(s.px(48)), Top: r.Top, Right: r.Right - int32(s.px(8)), Bottom: r.Bottom}
		drawText(di.Hdc, settingsPages[di.ItemID], settingsRes.font, colText, tr, dtVCenter|dtSingleLine|dtEndEllipsis)
		return
	}

	od := s.od[di.HwndItem]
	if od == nil {
		return
	}
	pressed := di.ItemState&odsSelected != 0
	fillRect(di.Hdc, r, *od.bg)
	text := getText(di.HwndItem)
	m := f(3) // margin kept for the focus ring
	cv := newCanvas(di.Hdc)
	var textCol rgb = colText
	var textRect = rect{Left: r.Left + int32(m), Top: r.Top, Right: r.Right - int32(m), Bottom: r.Bottom}
	textFlags := uintptr(dtCenter | dtVCenter | dtSingleLine)
	font := settingsRes.font

	switch od.kind {
	case odToggle:
		pw, ph := f(40), f(20)
		px, py := x+w-m-pw, y+(h-ph)/2
		if od.on {
			cv.fillRound(px, py, pw, ph, ph/2, colAccent)
			cv.fillEllipse(px+pw-f(4)-f(12), py+f(4), f(12), f(12), colOnAccent)
		} else {
			cv.card(px, py, pw, ph, ph/2, colField, colSwitchOff)
			cv.fillEllipse(px+f(4), py+f(4), f(12), f(12), colSwitchOff)
		}
		if focus {
			cv.strokeRound(px-f(2), py-f(2), pw+f(4), ph+f(4), ph/2+f(2), f(2), colText)
		}
		text = "Off"
		if od.on {
			text = "On"
		}
		textRect = rect{Left: r.Left, Top: r.Top, Right: int32(px) - int32(s.px(12)), Bottom: r.Bottom}
		textFlags = dtRight | dtVCenter | dtSingleLine
		textCol = colText2
	case odSegment, odButton, odAccent:
		fill, border := colButton, colButtonBorder
		if pressed {
			fill = colButtonDown
		}
		if od.kind == odAccent || (od.kind == odSegment && od.on) {
			fill, border, textCol = colAccent, colAccent, colOnAccent
			if pressed {
				fill, border = colAccentDown, colAccentDown
			}
		}
		cv.card(x+m, y+m, w-2*m, h-2*m, f(4), fill, border)
		if focus {
			cv.strokeRound(x+m-f(2), y+m-f(2), w-2*m+f(4), h-2*m+f(4), f(6), f(2), colText)
		}
	case odChevron:
		if pressed || (s.pick.open != nil && s.pick.open.arrow == di.HwndItem) {
			cv.fillRound(x+f(2), y+f(2), w-f(4), h-f(4), f(4), colNavSel)
		}
		text, font, textCol = glyphChevron, settingsRes.iconSmall, colText2
	}
	cv.close()
	drawText(di.Hdc, text, font, textCol, textRect, textFlags)
}
