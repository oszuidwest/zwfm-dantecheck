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
		Drops:    From(readDrops(a.Interface)), // first, because the deep sleep takes a second
		CPULimit: From(readCPULimit()), DeepSleep: From(readDeepSleep()), Soundcard: From(readSoundcard()),
		Throttle: From(readThrottle(registry.LOCAL_MACHINE, mediaPath)), Address: From(readAddress(a)),
	}
	f.readPower()
	var key registry.Key
	row, err := readRow(a.Interface)
	if err == nil {
		key, err = adapterKey(row.InterfaceGuid.String())
	}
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
		return nil, fmt.Errorf("cannot read the network adapter: %w", err)
	}
	return &row, nil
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
		return 0, fmt.Errorf("cannot read the device ID of the adapter: %w", err)
	}
	bus, _, _ := strings.Cut(device, `\`)
	return map[string]Medium{"PCI": Wired, "USB": USB}[strings.ToUpper(bus)], nil // anything else is Virtual
}

// readPowerOff reads whether Windows can turn off the adapter. Without a value it can.
func readPowerOff(key registry.Key) (bool, error) {
	const disablePM = 0x8 // NDIS_DEVICE_DISABLE_PM; the 24 that Microsoft mentions is this plus "do not wake"
	v, _, err := key.GetIntegerValue("PnPCapabilities")
	if errors.Is(err, registry.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read the Power Management setting of the adapter: %w", err)
	}
	return v&disablePM == 0, nil
}

func readFlowControl(key registry.Key) (Setting, error) {
	s := readSetting(key, "*FlowControl", "Flow Control")
	if s.Value == "" {
		return s, errors.New("no Flow Control setting found")
	}
	return s, nil
}

// readSetting reads a setting of the Advanced tab, with the name shown there, which is in the
// language of Windows. If the driver has no name for it, name is used.
func readSetting(adapter registry.Key, value, name string) Setting {
	v, _, _ := adapter.GetStringValue(value)
	shown, _ := readValue(adapter, `Ndi\params\`+value, "ParamDesc", registry.Key.GetStringValue)
	return Setting{cmp.Or(shown, name), v}
}

// adapterKey opens the registry key with the settings of the adapter.
func adapterKey(guid string) (registry.Key, error) {
	class, err := registry.OpenKey(registry.LOCAL_MACHINE, classPath, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return 0, fmt.Errorf("cannot read the network adapters: %w", err)
	}
	defer func() { _ = class.Close() }()
	names, err := class.ReadSubKeyNames(-1)
	if err != nil {
		return 0, fmt.Errorf("cannot read the network adapters: %w", err)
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
		return Driver{}, fmt.Errorf("cannot read the device ID of the adapter: %w", err)
	}
	service, err := readValue(registry.LOCAL_MACHINE, enumPath+device, "Service", registry.Key.GetStringValue)
	if err != nil {
		return Driver{}, err
	}
	image, err := readValue(registry.LOCAL_MACHINE, servicePath+service, "ImagePath", registry.Key.GetStringValue)
	if err != nil {
		return Driver{}, err
	}
	path, err := imagePath(image)
	if err != nil {
		return Driver{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Driver{}, fmt.Errorf("cannot read the driver file: %w", err)
	}
	d.File, d.Cx = filepath.Base(path), usesNetAdapterCx(data)
	return d, nil
}

var errNoValue = errors.New("the value does not exist")

// readValue reads one value of a key with get. Without that value, the error is errNoValue.
func readValue[T any](root registry.Key, path, name string, get func(registry.Key, string) (T, uint32, error)) (v T, err error) {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err == nil {
		v, _, err = get(k, name)
		_ = k.Close()
		if errors.Is(err, registry.ErrNotExist) {
			err = errNoValue
		}
	}
	if err != nil {
		err = fmt.Errorf("cannot read the registry value %s: %w", name, err)
	}
	return v, err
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
	idleDisable    = windows.GUID{Data1: 0x5d76a2ca, Data2: 0xe8c0, Data3: 0x402f, Data4: [8]byte{0xa1, 0x33, 0x21, 0x58, 0x49, 0x2d, 0x58, 0xad}}
	idleStateMax   = windows.GUID{Data1: 0x9943e905, Data2: 0x9a30, Data3: 0x4ec1, Data4: [8]byte{0x9b, 0x99, 0x44, 0xdd, 0x3b, 0x76, 0xf7, 0xa2}}
	sleepGroup     = windows.GUID{Data1: 0x238c9fa8, Data2: 0x0aad, Data3: 0x41ed, Data4: [8]byte{0x83, 0xf4, 0x97, 0xbe, 0x24, 0x2c, 0x8f, 0x20}}
	standbyAfter   = windows.GUID{Data1: 0x29f6c1db, Data2: 0x86da, Data3: 0x48c5, Data4: [8]byte{0x9f, 0xdb, 0xf2, 0xb6, 0x7b, 0x1f, 0x44, 0xda}}
	hibernateAfter = windows.GUID{Data1: 0x9d7815a6, Data2: 0x7ee4, Data3: 0x497e, Data4: [8]byte{0x88, 0x88, 0x51, 0x5a, 0x05, 0xf0, 0x23, 0x64}}
)

// readPlan reads a setting of a power plan for when the PC is plugged in.
func readPlan(id, group, setting *windows.GUID) (uint32, error) {
	var v uint32
	r, _, _ := readACValue.Call(0, uintptr(unsafe.Pointer(id)), uintptr(unsafe.Pointer(group)),
		uintptr(unsafe.Pointer(setting)), uintptr(unsafe.Pointer(&v)))
	if r != 0 {
		return 0, fmt.Errorf("cannot read the power plan: %w", syscall.Errno(r))
	}
	return v, nil
}

// readPower reads fast startup, the active power plan and the sleep timers of that plan.
func (f *Facts) readPower() {
	can, errCan := hibernates()
	f.FastBoot = From(false, errCan)
	if can { // otherwise fast startup does nothing
		v, err := readValue(registry.LOCAL_MACHINE, bootPath, "HiberbootEnabled", registry.Key.GetIntegerValue)
		f.FastBoot = From(v != 0, err)
	}
	var id *windows.GUID
	if r, _, _ := getActiveScheme.Call(0, uintptr(unsafe.Pointer(&id))); r != 0 {
		why := "cannot read the power plan: " + syscall.Errno(r).Error()
		f.Plan.Why, f.Sleep.Why = why, why
		return
	}
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(id))) }()
	minimum, err := readPlan(id, &processorGroup, &processorMin)
	name := make([]uint16, 256)
	size := uint32(2 * len(name))
	_, _, _ = readName.Call(0, uintptr(unsafe.Pointer(id)), 0, 0, uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(&size))) // can stay empty
	// These two are only for the text of another row, so they may fail.
	disabled, _ := readPlan(id, &processorGroup, &idleDisable)
	deepest, _ := readPlan(id, &processorGroup, &idleStateMax)
	f.Plan = From(Plan{windows.UTF16ToString(name), minimum, disabled == 1 || deepest == 1}, err)

	standby, err := readPlan(id, &sleepGroup, &standbyAfter)
	hibernate, errValue := readPlan(id, &sleepGroup, &hibernateAfter)
	if !can {
		hibernate = 0 // then this setting does nothing
	}
	f.Sleep = From(Sleep{time.Duration(standby) * time.Second, time.Duration(hibernate) * time.Second}, cmp.Or(err, errValue, errCan))
}

var getPwrCapabilities = powrprof.NewProc("GetPwrCapabilities")

// hibernates reports whether hibernation is on.
func hibernates() (bool, error) {
	const hiberFilePresent = 8 // place in SYSTEM_POWER_CAPABILITIES, which has 76 bytes
	var capabilities [128]byte
	if r, _, err := getPwrCapabilities.Call(uintptr(unsafe.Pointer(&capabilities[0]))); byte(r) == 0 {
		return false, fmt.Errorf("cannot read the hibernate state: %w", err)
	}
	return capabilities[hiberFilePresent] != 0, nil
}

// readThrottle reads whether Windows limits network traffic while audio plays. That is the
// default, also without a value. Only ffffffff turns it off.
func readThrottle(root registry.Key, path string) (bool, error) {
	v, err := readValue(root, path, "NetworkThrottlingIndex", registry.Key.GetIntegerValue)
	if errors.Is(err, errNoValue) {
		return true, nil
	}
	return v != 0xffffffff, err
}

var (
	pdh            = windows.NewLazySystemDLL("pdh.dll")
	pdhOpen        = pdh.NewProc("PdhOpenQueryW")
	pdhAdd         = pdh.NewProc("PdhAddEnglishCounterW")
	pdhCollect     = pdh.NewProc("PdhCollectQueryData")
	pdhFormatValue = pdh.NewProc("PdhGetFormattedCounterValue")
	pdhClose       = pdh.NewProc("PdhCloseQuery")
)

var getCPUSets = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemCpuSetInformation")

// cpuSet is the first part of SYSTEM_CPU_SET_INFORMATION.
type cpuSet struct {
	size, kind, _ uint32
	group         uint16
	number        uint8
	_             [3]uint8
	class         uint8
}

func readCores() ([]core, error) {
	data := make([]byte, 64<<10) // a record has 32 bytes, but that can grow
	var size uint32
	r, _, err := getCPUSets.Call(uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), uintptr(unsafe.Pointer(&size)), 0, 0)
	if uint32(r) == 0 {
		return nil, fmt.Errorf("cannot read the processor cores: %w", err)
	}
	var cores []core
	for data = data[:size]; len(data) > 0; {
		set := (*cpuSet)(unsafe.Pointer(&data[0]))
		if uintptr(set.size) < unsafe.Sizeof(*set) || int(set.size) > len(data) {
			return nil, errors.New("cannot read the processor cores: unknown format")
		}
		if set.kind == 0 { // the only kind so far
			cores = append(cores, core{name: fmt.Sprintf("%d,%d", set.group, set.number), class: set.class})
		}
		data = data[set.size:]
	}
	return cores, nil
}

func readCPULimit() (float64, error) {
	cores, err := readCores()
	if err != nil {
		return 0, err
	}
	cores = fastest(cores)
	paths := make([]string, len(cores))
	for i, c := range cores {
		paths[i] = `\Processor Information(` + c.name + `)\% Performance Limit`
	}
	limits, err := readCounters(0, paths...)
	if err != nil {
		return 0, err
	}
	for i := range cores {
		cores[i].limit = limits[i]
	}
	return lowestLimit(cores)
}

func readDeepSleep() (float64, error) {
	times, err := readCounters(time.Second, `\Processor Information(_Total)\% C2 Time`, `\Processor Information(_Total)\% C3 Time`)
	if err != nil {
		return 0, err
	}
	return times[0] + times[1], nil
}

// readCounters reads performance counters of Windows. Counters of time are measured between two
// readings, so they need a length.
func readCounters(length time.Duration, paths ...string) ([]float64, error) {
	var query uintptr
	failed := func(r uintptr) error { return fmt.Errorf("cannot read the performance counters: error 0x%x", r) }
	if r, _, _ := pdhOpen.Call(0, 0, uintptr(unsafe.Pointer(&query))); r != 0 {
		return nil, failed(r)
	}
	defer func() { _, _, _ = pdhClose.Call(query) }()
	counters := make([]uintptr, len(paths))
	for i, path := range paths {
		if r, _, _ := pdhAdd.Call(query, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(path))), 0, uintptr(unsafe.Pointer(&counters[i]))); r != 0 {
			return nil, failed(r)
		}
	}
	if r, _, _ := pdhCollect.Call(query); r != 0 {
		return nil, failed(r)
	}
	time.Sleep(length)
	if r, _, _ := pdhCollect.Call(query); r != 0 {
		return nil, failed(r)
	}
	const asDouble = 0x200
	values := make([]float64, len(paths))
	for i, counter := range counters {
		var v struct {
			status uint32
			_      uint32
			number float64
		}
		if r, _, _ := pdhFormatValue.Call(counter, asDouble, 0, uintptr(unsafe.Pointer(&v))); r != 0 || v.status > 1 {
			return nil, failed(max(r, uintptr(v.status)))
		}
		values[i] = v.number
	}
	return values, nil
}

// readSoundcard returns the services of Dante Virtual Soundcard that do not run.
func readSoundcard() (stopped []string, err error) {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, fmt.Errorf("cannot read the services: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(manager) }()
	for _, name := range []string{"dvs.manager", "DanteDiscovery"} {
		s, err := windows.OpenService(manager, windows.StringToUTF16Ptr(name), windows.SERVICE_QUERY_STATUS)
		var status windows.SERVICE_STATUS
		if err == nil {
			err = windows.QueryServiceStatus(s, &status)
			_ = windows.CloseServiceHandle(s)
		}
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) && name == "dvs.manager" {
			return nil, errors.New("not installed")
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read the service %s: %w", name, err)
		}
		if status.CurrentState != windows.SERVICE_RUNNING {
			stopped = append(stopped, name)
		}
	}
	return stopped, nil
}

func coreTimes() ([]coreTime, error) {
	rows := make([]coreTime, 256)
	var size uint32
	err := windows.NtQuerySystemInformation(windows.SystemProcessorPerformanceInformation, unsafe.Pointer(&rows[0]), uint32(len(rows))*uint32(unsafe.Sizeof(rows[0])), &size)
	if err != nil {
		return nil, fmt.Errorf("read the processor load: %w", err)
	}
	return rows[:size/uint32(unsafe.Sizeof(rows[0]))], nil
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
