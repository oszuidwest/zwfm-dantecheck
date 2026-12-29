package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rodrigocfd/windigo/co"
	"github.com/rodrigocfd/windigo/ui"
	"github.com/rodrigocfd/windigo/win"
	"golang.org/x/sys/windows"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// The icon and the manifest in the folder winres are in rsrc_windows_amd64.syso. After a change,
// run: go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64

// window shows a session with the controls of Windows itself.
type window struct {
	session *session
	view    view
	picked  string // name of the row that the user selected
	shown   row    // the row in detail

	main               *ui.Main
	adapters           *ui.ComboBox
	run, watch, stress *ui.Button
	title, text, band  *ui.Static // the banner
	paint              win.HBRUSH // behind it
	progress           *ui.ProgressBar
	rows               *ui.ListView
	detail             *ui.Edit
	status             *ui.StatusBar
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
	defer s.halt()
	if err := s.start(s.options); errors.Is(err, errNoAdapter) {
		s.choose("") // with another name, the user chooses from the list
	}
	w := &window{session: s}
	w.build()
	w.handle()
	w.main.RunAsMain()
	return nil
}

// build describes the window. Windows creates it later, in RunAsMain. It starts narrower than the
// user can make it, because the layouts of windigo do not work when it returns to its first size.
func (w *window) build() {
	pc, _ := os.Hostname()
	w.main = ui.NewMain(ui.OptsMain().Title("dantecheck - " + pc).ClassIconId(1).Size(ui.Dpi(640, 440)).
		Style(co.WS_OVERLAPPEDWINDOW | co.WS_CLIPCHILDREN | co.WS_VISIBLE))
	ui.NewStatic(w.main, ui.OptsStatic().Text("Network &adapter").Position(ui.Dpi(16, 19)))
	w.adapters = ui.NewComboBox(w.main, ui.OptsComboBox().Layout(ui.LAY_RESIZE_HOLD).Position(ui.Dpi(120, 15)).Width(ui.DpiX(146)))
	w.run = ui.NewButton(w.main, ui.OptsButton().Layout(ui.LAY_MOVE_HOLD).Position(ui.Dpi(278, 14)).Width(ui.DpiX(110)).Text("&Run check"))
	w.watch = ui.NewButton(w.main, ui.OptsButton().Layout(ui.LAY_MOVE_HOLD).Position(ui.Dpi(396, 14)).Width(ui.DpiX(110)).Text("&Watch..."))
	w.stress = ui.NewButton(w.main, ui.OptsButton().Layout(ui.LAY_MOVE_HOLD).Position(ui.Dpi(514, 14)).Width(ui.DpiX(110)).Text("&Stress test..."))
	w.title = ui.NewStatic(w.main, ui.OptsStatic().Layout(ui.LAY_RESIZE_HOLD).Position(ui.Dpi(32, 54)).Size(ui.Dpi(576, 36)).CtrlStyle(co.SS_NOPREFIX))
	w.text = ui.NewStatic(w.main, ui.OptsStatic().Layout(ui.LAY_RESIZE_HOLD).Position(ui.Dpi(32, 90)).Size(ui.Dpi(576, 57)).CtrlStyle(co.SS_NOPREFIX))
	w.band = ui.NewStatic(w.main, ui.OptsStatic().Layout(ui.LAY_RESIZE_HOLD).Position(ui.Dpi(16, 52)).Size(ui.Dpi(608, 96)).
		WndStyle(co.WS_CHILD|co.WS_VISIBLE|co.WS_CLIPSIBLINGS)) // behind the text
	w.progress = ui.NewProgressBar(w.main, ui.OptsProgressBar().Layout(ui.LAY_RESIZE_HOLD).Position(ui.Dpi(16, 151)).Size(ui.Dpi(608, 6)))
	w.rows = ui.NewListView(w.main, ui.OptsListView().Layout(ui.LAY_RESIZE_RESIZE).Position(ui.Dpi(16, 160)).Size(ui.Dpi(608, 104)).
		CtrlStyle(co.LVS_REPORT|co.LVS_NOSORTHEADER|co.LVS_SINGLESEL|co.LVS_SHOWSELALWAYS).
		CtrlExStyle(co.LVS_EX_FULLROWSELECT|co.LVS_EX_DOUBLEBUFFER).
		Column("Verdict", ui.DpiX(90)).Column("Check", ui.DpiX(200)).Column("Result", ui.DpiX(500)))
	w.detail = ui.NewEdit(w.main, ui.OptsEdit().Layout(ui.LAY_RESIZE_MOVE).Position(ui.Dpi(16, 272)).Width(ui.DpiX(608)).Height(ui.DpiY(136)).
		CtrlStyle(co.ES_MULTILINE|co.ES_READONLY|co.ES_AUTOVSCROLL).
		WndStyle(co.WS_CHILD|co.WS_VISIBLE|co.WS_TABSTOP|co.WS_VSCROLL))
	w.status = ui.NewStatusBar(w.main, ui.OptsStatusBar().FlexPart(1, "").FixedPart(ui.DpiX(170), "Version "+Version))
}

// handle connects the controls to the session.
func (w *window) handle() {
	const timer = 1
	w.main.On().WmCreate(func(ui.WmCreate) int {
		setFont(w.title, 20, co.FW_SEMIBOLD)
		setFont(w.text, 11, co.FW_NORMAL)
		w.refresh()
		// In the middle of the same display. A small one gets a shorter list.
		display, _ := w.main.Hwnd().MonitorFromWindow(co.MONITOR_DEFAULTTONEAREST).GetMonitorInfo()
		area := display.RcWork
		size := win.SIZE{Cx: min(int32(ui.DpiX(916)), area.Right-area.Left), Cy: min(int32(ui.DpiY(799)), area.Bottom-area.Top)}
		_ = w.main.Hwnd().MoveWindow(win.POINT{X: (area.Left + area.Right - size.Cx) / 2, Y: (area.Top + area.Bottom - size.Cy) / 2}, size, false)
		_ = w.main.Hwnd().SetTimer(timer, int(refreshEvery/time.Millisecond))
		return 0
	})
	w.main.On().WmTimer(timer, func() {
		if w.view.Busy {
			w.refresh()
		}
	})
	w.main.On().WmGetMinMaxInfo(func(p ui.WmGetMinMaxInfo) {
		p.Info().PtMinTrackSize = win.POINT{X: int32(ui.DpiX(720)), Y: int32(ui.DpiY(460))} // fits a display of 1366x768 at 150%
	})
	w.main.On().WmSize(func(ui.WmSize) {
		w.rows.LastCol().SetWidth(fillWidth)
		// Without the old pixels: a button can already cover the old place of the next one.
		_ = w.main.Hwnd().RedrawWindow(nil, 0, co.RDW_INVALIDATE|co.RDW_ERASE|co.RDW_ALLCHILDREN)
	})

	w.main.On().WmCtlColorStatic(func(p ui.WmCtlColor) win.HBRUSH {
		if c := p.HwndControl(); c != w.title.Hwnd() && c != w.text.Hwnd() && c != w.band.Hwnd() {
			return win.HBRUSH(w.main.Hwnd().DefWindowProc(co.WM_CTLCOLORSTATIC, p.Raw.WParam, p.Raw.LParam))
		}
		_, _ = p.Hdc().SetTextColor(win.RGB(255, 255, 255))
		_, _ = p.Hdc().SetBkMode(co.BKMODE_TRANSPARENT)
		return w.paint
	})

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
		if p.UNewState&co.LVIS_SELECTED != 0 {
			w.picked = w.view.Rows[p.IItem].Name
			w.explain(w.view.Rows[p.IItem])
		}
	})
	w.rows.On().NmCustomDraw(func(p *win.NMLVCUSTOMDRAW) co.CDRF {
		if p.Nmcd.DwDrawStage != co.CDDS_ITEMPREPAINT|co.CDDS_SUBITEM {
			return co.CDRF_NOTIFYSUBITEMDRAW // the same number as CDRF_NOTIFYITEMDRAW
		}
		p.ClrText = win.GetSysColor(co.COLOR_WINDOWTEXT)
		if i := int(p.Nmcd.DwItemSpec); p.ISubItem == 0 && i < len(w.view.Rows) {
			p.ClrText = colors[w.view.Rows[i].Level]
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
	was, now := w.view, w.session.view()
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
		_ = w.paint.DeleteObject()
		w.paint, _ = win.CreateBrushIndirect(&win.LOGBRUSH{Style: co.BRS_SOLID, Color: colors[now.Banner.Level]})
		_ = w.title.Hwnd().SetWindowText(now.Banner.Title)
		_ = w.text.Hwnd().SetWindowText(now.Banner.Text)
		_ = w.band.Hwnd().InvalidateRect(nil, true)
		w.progress.SetRange(0, now.Banner.Max).SetPos(now.Banner.Now)
		w.progress.Hwnd().ShowWindow(map[bool]co.SW{true: co.SW_SHOWNA, false: co.SW_HIDE}[now.Banner.Max > 0])
	}
	if now.Status != was.Status {
		w.status.Part(0).SetText(now.Status)
	}
	w.fill(was.Rows, now.Rows)
}

// LVSCW_AUTOSIZE_USEHEADER. SetWidthToFill of windigo panics if the user closed another column.
const fillWidth = -2

// fill updates the list. The row that the user selected stays selected, also in another place.
func (w *window) fill(was, now []row) {
	defer func(picked string) { w.picked = picked }(w.picked) // a selection by the program is not a choice of the user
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
		w.rows.LastCol().SetWidth(fillWidth)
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

// colors are dark enough for text on white, and for white text on them.
var colors = map[check.Level]win.COLORREF{
	check.Good: win.RGB(0, 108, 16), check.Unknown: win.RGB(77, 77, 77), check.Warning: win.RGB(148, 87, 0), check.Bad: win.RGB(181, 37, 38),
}

func setFont(s *ui.Static, points int, weight co.FW) {
	f := win.LOGFONT{Height: -int32(ui.DpiY(points * 96 / 72)), Weight: weight, Quality: co.QUALITY_CLEARTYPE}
	f.SetFaceName("Segoe UI")
	h, _ := win.CreateFontIndirect(&f) // without it, Windows uses its own font
	_, _ = s.Hwnd().SendMessage(co.WM_SETFONT, win.WPARAM(h), 1)
}

// alert shows a message and waits for OK.
func alert(text string) {
	_, _ = win.HWND(0).MessageBox(text, "dantecheck", co.MB_OK|co.MB_ICONINFORMATION)
}
