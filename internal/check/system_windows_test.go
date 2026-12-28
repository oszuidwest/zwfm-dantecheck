package check

import (
	"runtime"
	"slices"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

func TestUsesNetAdapterCx(t *testing.T) {
	text := utf16.Encode([]rune("..NetAdapterCx.."))
	data := unsafe.Slice((*byte)(unsafe.Pointer(&text[0])), 2*len(text))
	if !usesNetAdapterCx(data) || !usesNetAdapterCx(append([]byte{0}, data...)) {
		t.Error("the name is not found, or not at an odd place")
	}
	if usesNetAdapterCx([]byte("NetAdapterCx")) {
		t.Error("plain text does not count")
	}
}

func TestImagePath(t *testing.T) {
	windir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	want := windir + `\System32\drivers\x.sys`
	for _, in := range []string{`\SystemRoot\System32\drivers\x.sys`, `System32\drivers\x.sys`, `\??\` + want, want} {
		if got, err := imagePath(in); err != nil || got != want {
			t.Errorf("%s: %s, %v", in, got, err)
		}
	}
	if _, err := imagePath(""); err == nil {
		t.Error("an empty path must be an error")
	}
}

// The answers on a test machine are unknown, but there is something to read.
func TestCollect(t *testing.T) {
	adapters, err := dante.Adapters()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range adapters {
		f := Collect(a)
		t.Logf("%s: %+v", a.Name, f)
		if !f.Plan.Known || f.Plan.Value.Minimum > 100 {
			t.Errorf("power plan: %+v", f.Plan)
		}
		if !f.Drops.Known || !f.Address.Known {
			t.Errorf("counters %+v, address %+v", f.Drops, f.Address)
		}
		if !f.Sleep.Known || !f.FastBoot.Known || !f.Throttle.Known {
			t.Errorf("sleep %+v, fast startup %+v, throttling %+v", f.Sleep, f.FastBoot, f.Throttle)
		}
		// A virtual Hyper-V adapter is not in the registry. Then everything is unknown.
		if f.Driver.Known != (f.Medium.Known && f.Speed.Known && f.Savings.Known && f.PowerOff.Known) {
			t.Errorf("medium %+v, speed %+v, savings %+v, power off %+v", f.Medium, f.Speed, f.Savings, f.PowerOff)
		}
		f.Drops = From(Drops{}, nil)
		f.Recount(a.Interface)
		if f.Recount(a.Interface); f.Drops.Value.New != f.Drops.Value.Discards+f.Drops.Value.Errors {
			t.Errorf("counters after reading again: %+v", f.Drops)
		}
		found = found || f.Driver.Known && f.Driver.Value.File != ""
	}
	if !found {
		t.Error("no driver was read at all")
	}
}

// The same values as real adapters have, in a key of our own that is removed afterwards.
func TestReadSettings(t *testing.T) {
	const path = `SOFTWARE\dantecheck-test`
	key, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close(); _ = registry.DeleteKey(registry.CURRENT_USER, path) })

	if off, err := readPowerOff(key); err != nil || !off {
		t.Errorf("without a value, Windows can turn off the adapter: %v, %v", off, err)
	}
	for value, want := range map[uint32]bool{0: true, 16: true, 256: true, 8: false, 24: false, 280: false} {
		if err := key.SetDWordValue("PnPCapabilities", value); err != nil {
			t.Fatal(err)
		}
		if off, err := readPowerOff(key); err != nil || off != want {
			t.Errorf("PnPCapabilities %d: %v, %v", value, off, err)
		}
	}

	if on, err := readThrottle(registry.CURRENT_USER, path); err != nil || !on {
		t.Errorf("without a value, Windows limits traffic: %v, %v", on, err)
	}
	for value, want := range map[uint32]bool{10: true, 0xffffffff: false} {
		if err := key.SetDWordValue("NetworkThrottlingIndex", value); err != nil {
			t.Fatal(err)
		}
		if on, err := readThrottle(registry.CURRENT_USER, path); err != nil || on != want {
			t.Errorf("NetworkThrottlingIndex %d: %v, %v", value, on, err)
		}
	}
	if _, err := readThrottle(registry.CURRENT_USER, path+`\does-not-exist`); err == nil {
		t.Error("a missing key must be an error")
	}

	if _, err := readFlowControl(key); err == nil {
		t.Error("without the setting, flow control is unknown")
	}
	for value, want := range map[string]bool{"0": false, "3": true} {
		if err := key.SetStringValue("*FlowControl", value); err != nil {
			t.Fatal(err)
		}
		if s, err := readFlowControl(key); err != nil || s.Value != "0" != want || s.Name != "Flow Control" {
			t.Errorf("flow control %s: %v, %v", value, s, err)
		}
	}

	params, _, err := registry.CreateKey(key, `Ndi\params\*FlowControl`, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = params.Close()
		for _, sub := range []string{`Ndi\params\*FlowControl`, `Ndi\params`, `Ndi`} {
			_ = registry.DeleteKey(key, sub)
		}
	})
	if err := params.SetStringValue("ParamDesc", "Own name"); err != nil {
		t.Fatal(err)
	}
	if s, err := readFlowControl(key); err != nil || s.Name != "Own name" {
		t.Errorf("the name from the driver is missing: %+v, %v", s, err)
	}

	if got := readSavings(key); len(got) != 0 {
		t.Errorf("without settings: %+v", got)
	}
	for name, value := range map[string]string{"EEELinkAdvertisement": "1", "SipsEnabled": "0", "DMACoalescing": "250", "ULPMode": "1"} {
		if err := key.SetStringValue(name, value); err != nil {
			t.Fatal(err)
		}
	}
	want := []Setting{{"Energy-Efficient Ethernet", "1"}, {"System Idle Power Saver", "0"}, {"DMA Coalescing", "250"}}
	if got := readSavings(key); !slices.Equal(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}

	row := &windows.MibIfRow2{Type: windows.IF_TYPE_ETHERNET_CSMACD, PhysicalMediumType: 14}
	if _, err := readMedium(row, key); err == nil {
		t.Error("without a device ID, the kind of adapter is unknown")
	}
	for device, want := range map[string]Medium{
		`PCI\VEN_10EC&DEV_8168`: Wired, `USB\VID_0BDA&PID_8153`: USB, `ROOT\NET\0000`: Virtual,
	} {
		if err := key.SetStringValue("DeviceInstanceID", device); err != nil {
			t.Fatal(err)
		}
		if got, err := readMedium(row, key); err != nil || got != want {
			t.Errorf("%s: %v, %v", device, got, err)
		}
	}
	for medium, want := range map[uint32]Medium{1: WiFi, 9: WiFi, 10: Bluetooth} {
		if got, err := readMedium(&windows.MibIfRow2{PhysicalMediumType: medium}, key); err != nil || got != want {
			t.Errorf("medium %d: %v, %v", medium, got, err)
		}
	}
}

func TestCoreTimes(t *testing.T) {
	before, err := coreTimes()
	if err != nil || len(before) != runtime.NumCPU() {
		t.Fatalf("%d cores, %v", len(before), err)
	}
	runtime.LockOSThread()
	pin(0)
	for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); {
		calculate(1)
	}
	after, err := coreTimes()
	if err != nil {
		t.Fatal(err)
	}
	total, idle := after[0].total-before[0].total, after[0].idle-before[0].idle
	if total <= 0 || float64(idle) > 0.5*float64(total) {
		t.Errorf("the tied core was idle for %d of %d", idle, total)
	}
}

func TestRaisePriority(t *testing.T) {
	defer func() { _ = raisePriority(false) }()
	for high, want := range map[bool]uint32{true: windows.HIGH_PRIORITY_CLASS, false: windows.NORMAL_PRIORITY_CLASS} {
		if err := raisePriority(high); err != nil {
			t.Fatal(err)
		}
		if got, err := windows.GetPriorityClass(windows.CurrentProcess()); err != nil || got != want {
			t.Errorf("class %x, want %x, %v", got, want, err)
		}
	}
}

func TestRunProgram(t *testing.T) {
	if err := runProgram(t.Context()); err != nil {
		t.Error(err)
	}
}
