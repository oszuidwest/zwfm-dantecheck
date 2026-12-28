package main

import (
	"context"
	"crypto/rand"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

// The icon and the manifest in the folder winres are in rsrc_windows_amd64.syso. After a change,
// run: go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	getDpiForSystem  = user32.NewProc("GetDpiForSystem")
	getSystemMetrics = user32.NewProc("GetSystemMetrics")
	freeConsole      = windows.NewLazySystemDLL("kernel32.dll").NewProc("FreeConsole")
)

// showWindow shows the page in its own window, until someone closes it or ctx stops. After that
// it calls closed. WebView2, a part of Windows 11, draws the page.
func showWindow(ctx context.Context, url string, closed func()) error {
	runtime.LockOSThread() // a window belongs to one thread
	defer runtime.UnlockOSThread()
	_, _, _ = freeConsole.Call() // older Windows opens a console on double-click
	log.SetOutput(alerts{})      // the library logs its errors, and nobody would see them

	// Load DLLs from Windows only, not from the folder of this program.
	if err := windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32); err != nil {
		return err
	}
	if v, err := webviewloader.GetInstalledVersion(); err != nil || v == "" {
		return showInBrowser(url)
	}
	data, err := makeDataDir()
	if err != nil {
		return err
	}
	defer removeSoon(data)
	dpi, _, _ := getDpiForSystem.Call()
	screenWidth, _, _ := getSystemMetrics.Call(0)
	screenHeight, _, _ := getSystemMetrics.Call(1)
	w := openWindow(webview2.WebViewOptions{
		DataPath:  data,
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title: "dantecheck", IconId: 1, Center: true,
			Width: uint(min(960*dpi/96, screenWidth)), Height: uint(min(1100*dpi/96, screenHeight*9/10)),
		},
	})
	if w == nil {
		return nil // the library already showed any other error
	}
	defer context.AfterFunc(ctx, func() { w.Dispatch(w.Terminate) })()
	w.Navigate(url)
	w.Run()
	closed() // end the load first: removing the folder can take seconds
	return nil
}

// openWindow returns nil if someone closes the window before the page is there. The library
// panics then.
func openWindow(o webview2.WebViewOptions) webview2.WebView {
	defer func() { _ = recover() }()
	return webview2.NewWithOptions(o)
}

// makeDataDir makes a folder for WebView2. If dantecheck runs as administrator, WebView2 still
// runs as the signed-in user. So both have access, and other users do not.
func makeDataDir() (string, error) {
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	rights := "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + me.User.Sid.String() + ")"
	if user, err := desktopUser(); err == nil {
		rights += "(A;OICI;FA;;;" + user.String() + ")"
	}
	descriptor, err := windows.SecurityDescriptorFromString(rights)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(os.Getenv("ProgramData"), "dantecheck-"+rand.Text())
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return "", err
	}
	attributes := &windows.SecurityAttributes{SecurityDescriptor: descriptor}
	attributes.Length = uint32(unsafe.Sizeof(*attributes))
	return dir, windows.CreateDirectory(path, attributes)
}

// desktopUser returns the user of the desktop.
func desktopUser() (*windows.SID, error) {
	var pid uint32
	if _, err := windows.GetWindowThreadProcessId(windows.GetShellWindow(), &pid); err != nil {
		return nil, err
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(process) }()
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return nil, err
	}
	defer func() { _ = token.Close() }()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}

// removeSoon removes the folder. After closing, WebView2 needs some time to stop.
func removeSoon(dir string) {
	for range 50 {
		if os.RemoveAll(dir) == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// showInBrowser is for a PC without WebView2. The message box keeps the program running.
func showInBrowser(url string) error {
	if err := windows.ShellExecute(0, windows.StringToUTF16Ptr("open"), windows.StringToUTF16Ptr(url), nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return err
	}
	alert("WebView2 is not available. dantecheck opens in the browser:\n" + url + "\n\nClick OK to close dantecheck.")
	return nil
}

// alert shows a message and waits for OK.
func alert(text string) {
	t, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	_, _ = windows.MessageBox(0, t, windows.StringToUTF16Ptr("dantecheck"), windows.MB_OK|windows.MB_ICONINFORMATION)
}

type alerts struct{}

func (alerts) Write(b []byte) (int, error) {
	alert(string(b))
	return len(b), nil
}
