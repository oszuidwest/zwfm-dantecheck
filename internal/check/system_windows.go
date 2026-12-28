package check

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

const (
	classPath   = `SYSTEM\CurrentControlSet\Control\Class\{4d36e972-e325-11ce-bfc1-08002be10318}`
	enumPath    = `SYSTEM\CurrentControlSet\Enum\`
	servicePath = `SYSTEM\CurrentControlSet\Services\`
	bootPath    = `SYSTEM\CurrentControlSet\Control\Session Manager\Power`
	mediaPath   = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Multimedia\SystemProfile`
)

var uninstallPaths = []string{
	`SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`,
	`SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`,
}

// savings are the power-saving options that work while the cable is connected. For all of them, 0
// is off. They come from real adapters and from the driver files that ship with Windows. The name
// here is for drivers that have none of their own. A star means that Windows defines the value.
var savings = []struct{ value, name string }{
	{"*EEE", "Energy-Efficient Ethernet"},
	{"*SelectiveSuspend", "Selective Suspend"},
	// Realtek
	{"AdvancedEEE", "Advanced EEE"},
	{"EnableGreenEthernet", "Green Ethernet"},
	{"GigaLite", "Gigabit Lite"},
	{"PowerSavingMode", "Power Saving Mode"},
	{"AutoDisableGigabit", "Auto Disable Gigabit"},
	// Intel
	{"EEELinkAdvertisement", "Energy-Efficient Ethernet"},
	{"SipsEnabled", "System Idle Power Saver"},
	{"DMACoalescing", "DMA Coalescing"},
	// ASIX, JMicron and Atheros
	{"GreenEthernet", "Green Ethernet"},
	{"EnergyEfficientEthernet", "Energy-Efficient Ethernet"},
	{"PowerSavingEnable", "Power Saving Mode"},
}

// Collect reads the facts of this PC. It opens everything for reading only.
func Collect(a dante.Adapter) Facts {
	f := Facts{
		Plan: From(readPlan()), CPULimit: From(readCPULimit()), Soundcard: From(readSoundcard()),
		Sleep: From(readSleep()), FastBoot: From(readFastBoot()), Throttle: From(readThrottle(registry.LOCAL_MACHINE, mediaPath)),
		Drops: From(readDrops(a.Interface)), Address: From(readAddress(a)),
	}
	row, key, err := openAdapter(a.Interface)
	if err != nil {
		why := err.Error()
		f.Medium.Why, f.Driver.Why, f.Speed.Why, f.Savings.Why, f.PowerOff.Why, f.FlowControl.Why = why, why, why, why, why, why
		return f
	}
	defer func() { _ = key.Close() }()
	f.Medium = From(readMedium(row, key))
	f.Driver = From(readDriver(key))
	speed := Speed{Mbit: min(row.TransmitLinkSpeed, row.ReceiveLinkSpeed) / 1_000_000}
	if duplex := readSetting(key, "*SpeedDuplex", "Speed & Duplex"); duplex.Value != "" && duplex.Value != "0" { // "0" is automatic
		speed.Fixed = duplex.Name
	}
	f.Speed = From(speed, nil)
	f.Savings = From(readSavings(key), nil)
	f.PowerOff = From(readPowerOff(key))
	f.FlowControl = From(readFlowControl(key))
	return f
}

func readRow(ifi net.Interface) (*windows.MibIfRow2, error) {
	row := windows.MibIfRow2{InterfaceIndex: uint32(ifi.Index)}
	if err := windows.GetIfEntry2Ex(windows.MibIfEntryNormal, &row); err != nil {
		return nil, fmt.Errorf("read the network adapter: %w", err)
	}
	return &row, nil
}

func openAdapter(ifi net.Interface) (*windows.MibIfRow2, registry.Key, error) {
	row, err := readRow(ifi)
	if err != nil {
		return nil, 0, err
	}
	key, err := adapterKey(row.InterfaceGuid.String())
	return row, key, err
}

func readDrops(ifi net.Interface) (Drops, error) {
	row, err := readRow(ifi)
	if err != nil {
		return Drops{}, err
	}
	return Drops{Discards: row.InDiscards + row.OutDiscards, Errors: row.InErrors + row.OutErrors}, nil
}

// readMedium recognizes the kind of adapter by its medium and by the bus it is on.
func readMedium(row *windows.MibIfRow2, key registry.Key) (Medium, error) {
	const wirelessLAN, native80211, bluetooth = 1, 9, 10 // NDIS_PHYSICAL_MEDIUM
	switch {
	case row.Type == windows.IF_TYPE_IEEE80211, row.PhysicalMediumType == wirelessLAN, row.PhysicalMediumType == native80211:
		return WiFi, nil
	case row.PhysicalMediumType == bluetooth:
		return Bluetooth, nil
	}
	device, _, err := key.GetStringValue("DeviceInstanceID")
	if err != nil {
		return 0, fmt.Errorf("read the device ID of the adapter: %w", err)
	}
	switch bus, _, _ := strings.Cut(device, `\`); strings.ToUpper(bus) {
	case "PCI":
		return Wired, nil
	case "USB":
		return USB, nil
	}
	return Virtual, nil
}

// readPowerOff reads whether Windows can turn off the adapter. Without a value it can.
func readPowerOff(key registry.Key) (bool, error) {
	const disablePM = 0x8 // NDIS_DEVICE_DISABLE_PM; the 24 that Microsoft mentions is this plus "do not wake"
	v, _, err := key.GetIntegerValue("PnPCapabilities")
	if errors.Is(err, registry.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the power management of the adapter: %w", err)
	}
	return v&disablePM == 0, nil
}

func readFlowControl(key registry.Key) (Setting, error) {
	s := readSetting(key, "*FlowControl", "Flow Control")
	if s.Value == "" {
		return s, errors.New("this driver has no such setting")
	}
	return s, nil
}

// readSetting reads a setting of the Advanced tab, with the name shown there, which is in the
// language of Windows. If the driver has no name for it, name is used.
func readSetting(adapter registry.Key, value, name string) Setting {
	s := Setting{Name: name}
	s.Value, _, _ = adapter.GetStringValue(value)
	if k, err := registry.OpenKey(adapter, `Ndi\params\`+value, registry.QUERY_VALUE); err == nil {
		defer func() { _ = k.Close() }()
		shown, _, _ := k.GetStringValue("ParamDesc")
		s.Name = cmp.Or(shown, name)
	}
	return s
}

// adapterKey opens the registry key with the settings of the adapter.
func adapterKey(guid string) (registry.Key, error) {
	class, err := registry.OpenKey(registry.LOCAL_MACHINE, classPath, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return 0, fmt.Errorf("read the network adapters: %w", err)
	}
	defer func() { _ = class.Close() }()
	names, err := class.ReadSubKeyNames(-1)
	if err != nil {
		return 0, fmt.Errorf("read the network adapters: %w", err)
	}
	for _, name := range names {
		k, err := registry.OpenKey(class, name, registry.QUERY_VALUE)
		if err != nil {
			continue // nobody may read the key Properties
		}
		if id, _, err := k.GetStringValue("NetCfgInstanceId"); err == nil && strings.EqualFold(id, guid) {
			return k, nil
		}
		_ = k.Close()
	}
	return 0, errors.New("the settings of this adapter are not in the registry")
}

func readDriver(adapter registry.Key) (Driver, error) {
	var d Driver
	d.Version, _, _ = adapter.GetStringValue("DriverVersion")
	d.Provider, _, _ = adapter.GetStringValue("ProviderName")
	device, _, err := adapter.GetStringValue("DeviceInstanceID")
	if err != nil {
		return Driver{}, fmt.Errorf("read the device ID of the adapter: %w", err)
	}
	service, err := readString(enumPath+device, "Service")
	if err != nil {
		return Driver{}, err
	}
	image, err := readString(servicePath+service, "ImagePath")
	if err != nil {
		return Driver{}, err
	}
	path, err := imagePath(image)
	if err != nil {
		return Driver{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Driver{}, fmt.Errorf("read the driver: %w", err)
	}
	d.File, d.Cx = filepath.Base(path), usesNetAdapterCx(data)
	return d, nil
}

func readString(path, name string) (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
	if err != nil {
		return "", fmt.Errorf("read the registry, %s: %w", name, err)
	}
	defer func() { _ = k.Close() }()
	v, _, err := k.GetStringValue(name)
	if err != nil {
		return "", fmt.Errorf("read the registry, %s: %w", name, err)
	}
	return v, nil
}

// imagePath turns the location that Windows stores for a driver into a normal path.
func imagePath(image string) (string, error) {
	if image == "" {
		return "", errors.New("the path of the driver is empty")
	}
	if path, ok := strings.CutPrefix(image, `\??\`); ok {
		return path, nil
	}
	windir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", err
	}
	if len(image) > 12 && strings.EqualFold(image[:12], `\SystemRoot\`) {
		image = image[12:]
	}
	if filepath.IsAbs(image) {
		return image, nil
	}
	return filepath.Join(windir, image), nil
}

// usesNetAdapterCx recognizes the newer kind of driver by the name of the extension it loads.
func usesNetAdapterCx(data []byte) bool {
	name, err := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune("NetAdapterCx")))
	return err == nil && bytes.Contains(data, name)
}

func readSavings(adapter registry.Key) []Setting {
	var found []Setting
	for _, option := range savings {
		if s := readSetting(adapter, option.value, option.name); s.Value != "" {
			found = append(found, s)
		}
	}
	return found
}

var (
	powrprof        = windows.NewLazySystemDLL("powrprof.dll")
	getActiveScheme = powrprof.NewProc("PowerGetActiveScheme")
	readACValue     = powrprof.NewProc("PowerReadACValueIndex")
	readName        = powrprof.NewProc("PowerReadFriendlyName")

	processorGroup = windows.GUID{Data1: 0x54533251, Data2: 0x82be, Data3: 0x4824, Data4: [8]byte{0x96, 0xc1, 0x47, 0xb6, 0x0b, 0x74, 0x0d, 0x00}}
	processorMin   = windows.GUID{Data1: 0x893dee8e, Data2: 0x2bef, Data3: 0x41e0, Data4: [8]byte{0x89, 0xc6, 0xb5, 0x5d, 0x09, 0x29, 0x96, 0x4c}}
	sleepGroup     = windows.GUID{Data1: 0x238c9fa8, Data2: 0x0aad, Data3: 0x41ed, Data4: [8]byte{0x83, 0xf4, 0x97, 0xbe, 0x24, 0x2c, 0x8f, 0x20}}
	standbyAfter   = windows.GUID{Data1: 0x29f6c1db, Data2: 0x86da, Data3: 0x48c5, Data4: [8]byte{0x9f, 0xdb, 0xf2, 0xb6, 0x7b, 0x1f, 0x44, 0xda}}
	hibernateAfter = windows.GUID{Data1: 0x9d7815a6, Data2: 0x7ee4, Data3: 0x497e, Data4: [8]byte{0x88, 0x88, 0x51, 0x5a, 0x05, 0xf0, 0x23, 0x64}}
)

// scheme is the active power plan. Call close after use.
type scheme struct{ id *windows.GUID }

func activeScheme() (scheme, error) {
	var s scheme
	if r, _, _ := getActiveScheme.Call(0, uintptr(unsafe.Pointer(&s.id))); r != 0 {
		return s, fmt.Errorf("read the power plan: %w", syscall.Errno(r))
	}
	return s, nil
}

func (s scheme) close() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(s.id))) }

// value reads a setting for when the PC is plugged in.
func (s scheme) value(group, setting *windows.GUID) (uint32, error) {
	var v uint32
	r, _, _ := readACValue.Call(0, uintptr(unsafe.Pointer(s.id)), uintptr(unsafe.Pointer(group)),
		uintptr(unsafe.Pointer(setting)), uintptr(unsafe.Pointer(&v)))
	if r != 0 {
		return 0, fmt.Errorf("read the power plan: %w", syscall.Errno(r))
	}
	return v, nil
}

func readPlan() (Plan, error) {
	s, err := activeScheme()
	if err != nil {
		return Plan{}, err
	}
	defer s.close()
	var p Plan
	if p.Minimum, err = s.value(&processorGroup, &processorMin); err != nil {
		return Plan{}, err
	}
	name := make([]uint16, 256)
	size := uint32(2 * len(name))
	if r, _, _ := readName.Call(0, uintptr(unsafe.Pointer(s.id)), 0, 0, uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(&size))); r == 0 {
		p.Name = windows.UTF16ToString(name)
	}
	return p, nil
}

func readSleep() (Sleep, error) {
	s, err := activeScheme()
	if err != nil {
		return Sleep{}, err
	}
	defer s.close()
	standby, err := s.value(&sleepGroup, &standbyAfter)
	if err != nil {
		return Sleep{}, err
	}
	hibernate, err := s.value(&sleepGroup, &hibernateAfter)
	if err != nil {
		return Sleep{}, err
	}
	can, err := hibernates()
	if err != nil {
		return Sleep{}, err
	}
	if !can {
		hibernate = 0 // then this setting does nothing
	}
	return Sleep{time.Duration(standby) * time.Second, time.Duration(hibernate) * time.Second}, nil
}

var getPwrCapabilities = powrprof.NewProc("GetPwrCapabilities")

// hibernates reports whether hibernation is on.
func hibernates() (bool, error) {
	const hiberFilePresent = 8 // place in SYSTEM_POWER_CAPABILITIES, which has 76 bytes
	var capabilities [128]byte
	if r, _, err := getPwrCapabilities.Call(uintptr(unsafe.Pointer(&capabilities[0]))); byte(r) == 0 {
		return false, fmt.Errorf("read the hibernate state: %w", err)
	}
	return capabilities[hiberFilePresent] != 0, nil
}

// readFastBoot reads whether fast startup is on. It only works with hibernation.
func readFastBoot() (bool, error) {
	can, err := hibernates()
	if err != nil || !can {
		return false, err
	}
	v, found, err := readNumber(registry.LOCAL_MACHINE, bootPath, "HiberbootEnabled")
	if err == nil && !found {
		err = errors.New("the setting was not found")
	}
	return v != 0, err
}

// readThrottle reads whether Windows limits network traffic while audio plays. That is the
// default, also without a value. Only ffffffff turns it off.
func readThrottle(root registry.Key, path string) (bool, error) {
	v, found, err := readNumber(root, path, "NetworkThrottlingIndex")
	return !found || v != 0xffffffff, err
}

func readNumber(root registry.Key, path, name string) (v uint64, found bool, err error) {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err != nil {
		return 0, false, fmt.Errorf("read the registry, %s: %w", name, err)
	}
	defer func() { _ = k.Close() }()
	v, _, err = k.GetIntegerValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the registry, %s: %w", name, err)
	}
	return v, true, nil
}

var (
	pdh            = windows.NewLazySystemDLL("pdh.dll")
	pdhOpen        = pdh.NewProc("PdhOpenQueryW")
	pdhAdd         = pdh.NewProc("PdhAddEnglishCounterW")
	pdhCollect     = pdh.NewProc("PdhCollectQueryData")
	pdhFormatValue = pdh.NewProc("PdhGetFormattedCounterValue")
	pdhClose       = pdh.NewProc("PdhCloseQuery")
)

func readCPULimit() (float64, error) {
	var query, counter uintptr
	failed := func(r uintptr) error { return fmt.Errorf("read the performance limit: error 0x%x", r) }
	if r, _, _ := pdhOpen.Call(0, 0, uintptr(unsafe.Pointer(&query))); r != 0 {
		return 0, failed(r)
	}
	defer func() { _, _, _ = pdhClose.Call(query) }()
	path, err := windows.UTF16PtrFromString(`\Processor Information(_Total)\% Performance Limit`)
	if err != nil {
		return 0, err
	}
	if r, _, _ := pdhAdd.Call(query, uintptr(unsafe.Pointer(path)), 0, uintptr(unsafe.Pointer(&counter))); r != 0 {
		return 0, failed(r)
	}
	if r, _, _ := pdhCollect.Call(query); r != 0 {
		return 0, failed(r)
	}
	time.Sleep(200 * time.Millisecond)
	if r, _, _ := pdhCollect.Call(query); r != 0 {
		return 0, failed(r)
	}
	const asDouble = 0x200
	var v struct {
		status uint32
		_      uint32
		number float64
	}
	if r, _, _ := pdhFormatValue.Call(counter, asDouble, 0, uintptr(unsafe.Pointer(&v))); r != 0 || v.status > 1 {
		return 0, failed(max(r, uintptr(v.status)))
	}
	if v.number <= 0 {
		return 0, errors.New("no valid performance limit reported by Windows")
	}
	return v.number, nil
}

func readSoundcard() (Soundcard, error) {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return Soundcard{}, fmt.Errorf("read the services: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(manager) }()
	found := Soundcard{Version: soundcardVersion()}
	for _, name := range []string{"dvs.manager", "DanteDiscovery"} {
		running, err := serviceRuns(manager, name)
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) && name == "dvs.manager" {
			return Soundcard{}, errors.New("not installed")
		}
		if err != nil {
			return Soundcard{}, fmt.Errorf("read the service %s: %w", name, err)
		}
		if !running {
			found.Stopped = append(found.Stopped, name)
		}
	}
	return found, nil
}

func serviceRuns(manager windows.Handle, name string) (bool, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	s, err := windows.OpenService(manager, p, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseServiceHandle(s) }()
	var status windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(s, &status); err != nil {
		return false, err
	}
	return status.CurrentState == windows.SERVICE_RUNNING, nil
}

func soundcardVersion() string {
	for _, path := range uninstallPaths {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		names, _ := k.ReadSubKeyNames(-1)
		_ = k.Close()
		for _, name := range names {
			if display, err := readString(path+`\`+name, "DisplayName"); err == nil && display == "Dante Virtual Soundcard" {
				if version, err := readString(path+`\`+name, "DisplayVersion"); err == nil {
					return version
				}
			}
		}
	}
	return ""
}

func coreTimes() ([]coreTime, error) {
	// SYSTEM_PROCESSOR_PERFORMANCE_INFORMATION. The kernel time includes the idle time.
	type info struct {
		idle, kernel, user, dpc, interrupt int64
		interrupts                         uint32
		_                                  uint32
	}
	rows := make([]info, 256)
	var size uint32
	err := windows.NtQuerySystemInformation(windows.SystemProcessorPerformanceInformation, unsafe.Pointer(&rows[0]), uint32(len(rows))*uint32(unsafe.Sizeof(rows[0])), &size)
	if err != nil {
		return nil, fmt.Errorf("read the processor load: %w", err)
	}
	var cores []coreTime
	for _, r := range rows[:size/uint32(unsafe.Sizeof(rows[0]))] {
		cores = append(cores, coreTime{r.idle, r.kernel + r.user})
	}
	return cores, nil
}

func raisePriority(high bool) error {
	class := uint32(windows.NORMAL_PRIORITY_CLASS)
	if high {
		class = windows.HIGH_PRIORITY_CLASS
	}
	return windows.SetPriorityClass(windows.CurrentProcess(), class)
}

var setThreadAffinityMask = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadAffinityMask")

// pin ties the current thread to a core. If that fails, the load per core shows it.
func pin(core int) {
	if core < strconv.IntSize {
		_, _, _ = setThreadAffinityMask.Call(uintptr(windows.CurrentThread()), uintptr(1)<<core)
	}
}

func runProgram(ctx context.Context) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "cmd.exe"), "/d", "/c", "exit")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Run()
}
