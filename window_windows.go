package main

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/rodrigocfd/windigo/co"
	"github.com/rodrigocfd/windigo/ui"
	"github.com/rodrigocfd/windigo/win"
	"golang.org/x/sys/windows"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// The icon and the manifest in the folder winres are in rsrc_windows_amd64.syso. After a change,
// run: go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64

// The function in windigo counts bytes instead of characters, which goes wrong with accents.
var drawText = windows.NewLazySystemDLL("user32.dll").NewProc("DrawTextW")

// window shows a session with the controls of Windows itself.
type window struct {
	session *session
	view    view
	picked  string // name of the row that the user selected
	filling bool   // the program changes the list, not the user
	shown   row    // the row in detail

	main               *ui.Main
	adapters           *ui.ComboBox
	run, watch, stress *ui.Button
	banner             *ui.Static
	progress           *ui.ProgressBar
	rows               *ui.ListView
	detail             *ui.Edit
	status             *ui.StatusBar
	large, normal      win.HFONT // for the banner
}

// showWindow shows the window until someone closes it.
func showWindow(s *session) (err error) {
	runtime.LockOSThread() // a window belongs to one thread
	defer runtime.UnlockOSThread()
	_ = win.FreeConsole() // older Windows opens a console on double-click

	// Load DLLs from Windows only, not from the folder of this program.
	if err := windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32); err != nil {
		return err
	}
	defer func() { // the library panics on an error, and nobody would see it
		if problem := recover(); problem != nil {
			err = fmt.Errorf("the window failed: %v", problem)
		}
	}()
	w := &window{session: s}
	w.build()
	w.handle()
	w.main.RunAsMain()
	return nil
}

// build describes the window. Windows creates it later, in RunAsMain.
func (w *window) build() {
	// Sizes are for a display without scaling. A small screen gets a shorter list.
	width := min(ui.DpiX(900), int(win.GetSystemMetrics(co.SM_CXSCREEN)))
	height := min(ui.DpiY(760), int(win.GetSystemMetrics(co.SM_CYSCREEN))*85/100)
	pc, _ := os.Hostname()
	w.main = ui.NewMain(ui.OptsMain().Title("dantecheck - "+pc).ClassIconId(1).Center(true).Size(width, height).
		Style(co.WS_OVERLAPPEDWINDOW | co.WS_CLIPCHILDREN | co.WS_VISIBLE))
	ui.NewStatic(w.main, ui.OptsStatic().Text("Network &adapter").Position(ui.Dpi(16, 19)))
	w.adapters = ui.NewComboBox(w.main, ui.OptsComboBox())
	w.run = ui.NewButton(w.main, ui.OptsButton().Text("&Run check"))
	w.watch = ui.NewButton(w.main, ui.OptsButton().Text("&Watch..."))
	w.stress = ui.NewButton(w.main, ui.OptsButton().Text("&Stress test..."))
	w.banner = ui.NewStatic(w.main, ui.OptsStatic().CtrlStyle(co.SS_OWNERDRAW))
	w.progress = ui.NewProgressBar(w.main, ui.OptsProgressBar())
	w.rows = ui.NewListView(w.main, ui.OptsListView().
		CtrlStyle(co.LVS_REPORT|co.LVS_NOSORTHEADER|co.LVS_SINGLESEL|co.LVS_SHOWSELALWAYS).
		CtrlExStyle(co.LVS_EX_FULLROWSELECT|co.LVS_EX_DOUBLEBUFFER).
		Column("Verdict", ui.DpiX(90)).Column("Check", ui.DpiX(200)).Column("Result", ui.DpiX(500)))
	w.detail = ui.NewEdit(w.main, ui.OptsEdit().
		CtrlStyle(co.ES_MULTILINE|co.ES_READONLY|co.ES_AUTOVSCROLL).
		WndStyle(co.WS_CHILD|co.WS_VISIBLE|co.WS_TABSTOP|co.WS_VSCROLL))
	w.status = ui.NewStatusBar(w.main, ui.OptsStatusBar().FlexPart(1, "").FixedPart(ui.DpiX(170), "Version "+Version))
}

// arrange puts the controls in a window of this size. The layouts of windigo do not come back
// when the window returns to its first size, for example after maximizing.
func (w *window) arrange(size win.SIZE) {
	x, y, width, height := ui.DpiX, ui.DpiY, int(size.Cx), int(size.Cy)
	// Without the old pixels: a button can already cover the old place of the next one.
	place := func(control ui.Window, left, top, right, bottom int) {
		_ = control.Hwnd().SetWindowPos(0, win.POINT{X: int32(left), Y: int32(top)},
			win.SIZE{Cx: int32(right - left), Cy: int32(bottom - top)}, co.SWP_NOZORDER|co.SWP_NOACTIVATE|co.SWP_NOCOPYBITS)
	}
	left, right := x(16), width-x(16)
	buttonWidth, gap := x(110), x(8)
	buttons := right - 3*buttonWidth - 2*gap
	place(w.adapters, x(120), y(15), buttons-x(12), y(41))
	for i, button := range []*ui.Button{w.run, w.watch, w.stress} {
		start := buttons + (buttonWidth+gap)*i
		place(button, start, y(14), start+buttonWidth, y(40))
	}
	detail := height - y(136+8+24) // the status bar is below it
	place(w.banner, left, y(52), right, y(144))
	place(w.progress, left, y(148), right, y(154))
	place(w.rows, left, y(160), right, detail-y(8))
	place(w.detail, left, detail, right, detail+y(136))
	w.rows.LastCol().SetWidthToFill()
}

// handle connects the controls to the session.
func (w *window) handle() {
	const timer = 1
	w.main.On().WmCreate(func(ui.WmCreate) int {
		w.large, w.normal = font(20, co.FW_SEMIBOLD), font(11, co.FW_NORMAL)
		w.refresh()
		_ = w.main.Hwnd().SetTimer(timer, int(refreshEvery/time.Millisecond))
		return 0
	})
	w.main.On().WmTimer(timer, func() {
		if w.view.Busy {
			w.refresh()
		}
	})
	w.main.On().WmGetMinMaxInfo(func(p ui.WmGetMinMaxInfo) {
		p.Info().PtMinTrackSize = win.POINT{X: int32(ui.DpiX(720)), Y: int32(ui.DpiY(500))}
	})
	w.main.On().WmSize(func(p ui.WmSize) {
		if p.Request() != co.SIZE_REQ_MINIMIZED {
			w.arrange(p.ClientAreaSize())
		}
	})
	w.main.On().WmDrawItem(func(p ui.WmDrawItem) { w.drawBanner(p.DrawItemStruct()) })

	w.adapters.On().CbnDropDown(w.refresh) // adapters come and go
	w.adapters.On().CbnSelChange(func() {
		if i := w.adapters.SelectedIndex(); i >= 0 {
			w.session.choose(w.view.Adapters[i].Name)
		}
		w.refresh()
	})
	w.run.On().BnClicked(func() {
		if w.view.Busy {
			w.session.stop()
			w.refresh()
		} else {
			w.start(w.session.options)
		}
	})
	w.watch.On().BnClicked(func() {
		if w.ask("Start a watch?", "Use a watch if the problem comes and goes. It listens until you click Stop, for at most 7 days. "+
			"It lists late packets with the time, and saves a report on this PC. It puts almost no load on this PC.",
			"Start watch") == 0 {
			w.start(w.session.options.forWatch())
		}
	})
	w.stress.On().BnClicked(func() {
		text := "The stress test loads the processor, memory and disk for about 5 minutes, and checks for late packets. Audio may drop out."
		if len(w.view.Flows) > 0 {
			text += "\n\nFlows to and from this PC: " + strings.Join(w.view.Flows, ", ") + "."
		}
		answer := w.ask("Is this PC off air and not recording?", text,
			"Off air: start, and stop at the first late packet to or from this PC", "Off air: start, and run all phases")
		if answer >= 0 {
			w.start(w.session.options.forStress(check.Phases(), answer == 0))
		}
	})

	w.rows.On().LvnItemChanged(func(p *win.NMLISTVIEW) {
		if !w.filling && p.UNewState&co.LVIS_SELECTED != 0 {
			w.picked = w.view.Rows[p.IItem].Name
			w.explain(w.view.Rows[p.IItem])
		}
	})
	w.rows.On().NmCustomDraw(func(p *win.NMLVCUSTOMDRAW) co.CDRF {
		switch p.Nmcd.DwDrawStage {
		case co.CDDS_PREPAINT:
			return co.CDRF_NOTIFYITEMDRAW
		case co.CDDS_ITEMPREPAINT:
			return co.CDRF_NOTIFYSUBITEMDRAW
		case co.CDDS_ITEMPREPAINT | co.CDDS_SUBITEM:
			p.ClrText = win.GetSysColor(co.COLOR_WINDOWTEXT)
			if i := int(p.Nmcd.DwItemSpec); p.ISubItem == 0 && i < len(w.view.Rows) {
				if color, ok := verdictColors[w.view.Rows[i].Level]; ok {
					p.ClrText = color
				}
			}
		}
		return co.CDRF_DODEFAULT
	})
}

func (w *window) start(o options) {
	w.picked = ""
	_ = w.session.start(o) // the banner shows the error
	w.refresh()
}

// ask shows a question with a button for every answer, and Cancel. It returns the index of the
// answer, or -1 for Cancel.
func (w *window) ask(question, text string, answers ...string) int {
	const first = 100
	config := &win.TASKDIALOGCONFIG{
		HwndParent: w.main.Hwnd(), WindowTitle: "dantecheck", MainInstruction: question, Content: text,
		CommonButtons: co.TDCBF_CANCEL, DefaultButtonId: uint16(co.ID_CANCEL),
		Flags: co.TDF_ALLOW_DIALOG_CANCELLATION | co.TDF_POSITION_RELATIVE_TO_WINDOW | co.TDF_USE_COMMAND_LINKS,
	}
	for i, answer := range answers {
		config.Buttons = append(config.Buttons, win.TASKDIALOG_BUTTON{Id: co.ID(first + i), Text: answer})
	}
	id, err := win.TaskDialogIndirect(config)
	if err != nil {
		alert("Cannot show the question: " + err.Error())
	}
	return max(-1, int(id)-first)
}

// refresh shows the latest state. It leaves alone what is still the same, because that flickers.
func (w *window) refresh() {
	was, now := w.view, w.session.view(time.Now())
	w.view = now

	same := func(a, b dante.Adapter) bool { return a.Name == b.Name && a.IP == b.IP }
	if !slices.EqualFunc(was.Adapters, now.Adapters, same) {
		w.adapters.DeleteAllItems()
		for _, a := range now.Adapters {
			w.adapters.AddItem(a.Name + " (" + a.IP.String() + ")")
		}
	}
	if w.adapters.SelectedIndex() != now.Chosen {
		w.adapters.SelectIndex(now.Chosen)
	}
	w.adapters.Hwnd().EnableWindow(!now.Busy)
	w.run.Hwnd().EnableWindow(now.Chosen >= 0 && !now.Stopping)
	if now.Busy != was.Busy {
		w.run.SetText(map[bool]string{true: "S&top", false: "&Run check"}[now.Busy])
	}
	w.watch.Hwnd().EnableWindow(now.Checked)
	w.stress.Hwnd().EnableWindow(now.Checked)

	if now.Banner != was.Banner {
		_ = w.banner.Hwnd().SetWindowText(now.Banner.Title + ". " + now.Banner.Text) // for screen readers
		_ = w.banner.Hwnd().InvalidateRect(nil, true)
		w.progress.SetRange(0, now.Banner.Max).SetPos(now.Banner.Now)
		w.progress.Hwnd().ShowWindow(map[bool]co.SW{true: co.SW_SHOWNA, false: co.SW_HIDE}[now.Banner.Max > 0])
	}
	if now.Status != was.Status {
		w.status.Part(0).SetText(now.Status)
	}
	w.fill(was.Rows, now.Rows)
}

// fill updates the list. The row that the user selected stays selected, also in another place.
func (w *window) fill(was, now []row) {
	w.filling = true
	defer func() { w.filling = false }()
	for i := len(was) - 1; i >= len(now); i-- {
		w.rows.Item(i).Delete()
	}
	for i, r := range now {
		if i >= len(was) {
			w.rows.AddItem(r.Verdict, r.Name, r.Found)
		} else if r != was[i] {
			w.rows.Item(i).SetText(0, r.Verdict).SetText(1, r.Name).SetText(2, r.Found)
		}
	}
	if len(now) != len(was) { // the scroll bar comes or goes
		w.rows.LastCol().SetWidthToFill()
	}
	if len(now) == 0 {
		w.explain(row{})
		return
	}
	selected := max(0, slices.IndexFunc(now, func(r row) bool { return r.Name == w.picked }))
	if item := w.rows.Item(selected); !item.IsSelected() {
		item.Select(true).Focus()
	}
	w.explain(now[selected])
}

// explain shows everything about a row below the list.
func (w *window) explain(r row) {
	if r.Detail != w.shown.Detail {
		line, _ := w.detail.Hwnd().SendMessage(co.EM_GETFIRSTVISIBLELINE, 0, 0)
		w.detail.SetText(strings.ReplaceAll(r.Detail, "\n", "\r\n")) // this scrolls to the top
		if r.Name == w.shown.Name {
			_, _ = w.detail.Hwnd().SendMessage(co.EM_LINESCROLL, 0, win.LPARAM(line))
		}
	}
	w.shown = r
}

var (
	verdictColors = map[check.Level]win.COLORREF{
		check.Good: win.RGB(0, 108, 16), check.Warning: win.RGB(148, 87, 0), check.Bad: win.RGB(196, 43, 44),
	}
	bannerColors = map[check.Level]win.COLORREF{
		check.Good: win.RGB(0, 108, 16), check.Unknown: win.RGB(77, 77, 77), check.Warning: win.RGB(251, 179, 21), check.Bad: win.RGB(181, 37, 38),
	}
)

func (w *window) drawBanner(d *win.DRAWITEMSTRUCT) {
	b, area := w.view.Banner, d.RcItem
	brush, err := win.CreateBrushIndirect(&win.LOGBRUSH{Style: co.BRS_SOLID, Color: bannerColors[b.Level]})
	if err != nil {
		return
	}
	defer func() { _ = brush.DeleteObject() }()
	_ = d.Hdc.FillRect(&area, brush)
	ink := win.RGB(255, 255, 255)
	if b.Level == check.Warning {
		ink = win.RGB(25, 25, 25)
	}
	_, _ = d.Hdc.SetTextColor(ink)
	_, _ = d.Hdc.SetBkMode(co.BKMODE_TRANSPARENT)
	write := func(f win.HFONT, text string, top int, format co.DT) {
		area := win.RECT{Left: area.Left + int32(ui.DpiX(16)), Top: area.Top + int32(ui.DpiY(top)), Right: area.Right - int32(ui.DpiX(16)), Bottom: area.Bottom}
		t, err := windows.UTF16PtrFromString(text)
		if err != nil {
			return
		}
		if old, err := d.Hdc.SelectObjectFont(f); err == nil {
			_, _, _ = drawText.Call(uintptr(d.Hdc), uintptr(unsafe.Pointer(t)), ^uintptr(0), uintptr(unsafe.Pointer(&area)), uintptr(format|co.DT_NOPREFIX))
			_, _ = d.Hdc.SelectObjectFont(old)
		}
	}
	write(w.large, b.Title, 6, co.DT_SINGLELINE)
	write(w.normal, b.Text, 44, co.DT_WORDBREAK|co.DT_END_ELLIPSIS)
}

func font(points int, weight co.FW) win.HFONT {
	f := win.LOGFONT{Height: -int32(ui.DpiY(points * 96 / 72)), Weight: weight, Quality: co.QUALITY_CLEARTYPE}
	f.SetFaceName("Segoe UI")
	h, _ := win.CreateFontIndirect(&f) // without it, Windows uses its own font
	return h
}

// alert shows a message and waits for OK.
func alert(text string) {
	_, _ = win.HWND(0).MessageBox(text, "dantecheck", co.MB_OK|co.MB_ICONINFORMATION)
}
