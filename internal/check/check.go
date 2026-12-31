// Package check judges whether a Windows PC is ready for Dante. It only reads.
package check

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// Level is a verdict. A higher one is more serious.
type Level int

// All verdicts. The zero value is unknown: what we do not know never turns green.
const (
	Good Level = iota - 1
	Unknown
	Warning
	Bad
)

func (l Level) String() string { return [...]string{"OK", "Unknown", "Warning", "Problem"}[l+1] }

// Result is one row of the report.
type Result struct {
	Name   string
	About  string // explanation; empty in the stress test
	Level  Level
	Found  string
	Advice string

	Live    bool         // can still change while listening
	Symptom bool         // shows that audio arrives late; the cause is in another row
	Flows   []dante.Flow // the flows behind this row
	Events  []Event      // the events behind this row, oldest first
}

// Worst returns the most serious verdict. Without results that is unknown.
func Worst(results []Result) Level {
	if len(results) == 0 {
		return Unknown
	}
	return slices.MaxFunc(results, func(a, b Result) int { return cmp.Compare(a.Level, b.Level) }).Level
}

// Write prints the report.
func Write(w io.Writer, results []Result) {
	for _, r := range results {
		fmt.Fprintf(w, "%-8s %-28s %s\n", r.Level, r.Name, r.Found)
		if r.Advice != "" {
			fmt.Fprintf(w, "%-37s > %s\n", "", r.Advice)
		}
	}
}

// Fact is something we read on the PC. The zero value was not read.
type Fact[T any] struct {
	Value T
	Known bool
	Why   string // why it is not known
}

// From turns a value and an error into a fact.
func From[T any](v T, err error) Fact[T] {
	if err != nil {
		return Fact[T]{Why: err.Error()}
	}
	return Fact[T]{Value: v, Known: true}
}

// Medium is the kind of network adapter.
type Medium int

// All kinds. The zero value is anything that is not a real adapter, such as a network bridge.
const (
	Virtual Medium = iota
	Wired
	USB
	WiFi
	Bluetooth
)

// Driver is the driver of the network adapter.
type Driver struct {
	File, Version, Provider string
	Cx                      bool // the newer kind, NetAdapterCx
}

// Speed is the speed of the connection.
type Speed struct {
	Mbit  uint64
	Fixed string // the setting that fixes the speed; empty is automatic
}

// Setting is a setting of the network adapter, named as on its Advanced tab.
type Setting struct{ Name, Value string }

// Drops are the counters of the network adapter since it started.
type Drops struct {
	Discards, Errors uint64
	New              uint64 // since we listen
}

// Address is the subnet of the network adapter.
type Address struct {
	Subnet netip.Prefix
	Shared []string // other adapters that overlap with it
}

// Plan is the power plan.
type Plan struct {
	Name    string
	Minimum uint32 // minimum processor state when plugged in, in percent
	NoDeep  bool   // keeps the processor out of deep sleep when plugged in
}

// Sleep is how long Windows waits before it sleeps when plugged in. Zero is never.
type Sleep struct{ Standby, Hibernate time.Duration }

// Facts is everything we read on the PC.
type Facts struct {
	Medium      Fact[Medium]
	Speed       Fact[Speed]
	Address     Fact[Address]
	Driver      Fact[Driver]
	FlowControl Fact[Setting]
	Savings     Fact[[]Setting]
	PowerOff    Fact[bool] // Windows can turn off the adapter
	Drops       Fact[Drops]

	Plan      Fact[Plan]
	Sleep     Fact[Sleep]
	FastBoot  Fact[bool]
	CPULimit  Fact[float64] // how fast the slowest of the fast cores can run now, in percent
	DeepSleep Fact[float64] // how long the processor is in sleep state C2 or deeper, in percent
	Throttle  Fact[bool]    // Windows limits network traffic while audio plays

	Soundcard Fact[[]string] // services of Dante Virtual Soundcard that do not run
	Network   Fact[dante.Snapshot]
}

// Recount reads the counters of the adapter again and adds up what is new.
func (f *Facts) Recount(ifi net.Interface) {
	now, err := readDrops(ifi)
	if err != nil {
		return // without the adapter, the last counters still stand
	}
	if f.Drops.Known {
		now.New = f.Drops.Value.New + f.Drops.Value.until(now)
	}
	f.Drops = From(now, nil)
}

// until returns the increase from d to now. A lower count means that the counters started again.
func (d Drops) until(now Drops) uint64 {
	before, after := d.Discards+d.Errors, now.Discards+now.Errors
	if after < before {
		return after
	}
	return after - before
}

// readAddress looks for other adapters in the same subnet, with all their addresses.
func readAddress(a dante.Adapter) (Address, error) {
	all, err := net.Interfaces()
	if err != nil {
		return Address{}, fmt.Errorf("cannot list the network adapters: %w", err)
	}
	found := Address{Subnet: a.Subnet}
	for _, ifi := range all {
		if ifi.Index == a.Index || ifi.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			return Address{}, fmt.Errorf("cannot read the addresses of %q: %w", ifi.Name, err)
		}
		if overlaps(a.Subnet, addrs) {
			found.Shared = append(found.Shared, ifi.Name)
		}
	}
	return found, nil
}

func overlaps(subnet netip.Prefix, addrs []net.Addr) bool {
	return slices.ContainsFunc(addrs, func(a net.Addr) bool {
		other, err := netip.ParsePrefix(a.String())
		return err == nil && subnet.Overlaps(other)
	})
}

// core is a logical processor.
type core struct {
	name  string  // group and number, the instance name of its counter with one group and one NUMA node
	class uint8   // a higher class is a faster kind of core
	limit float64 // how fast it can run now, in percent
}

// fastest returns the cores of the fastest kind. Windows compares every core with the rated speed
// of that kind, so efficiency cores can stay below 100% when nothing is wrong.
func fastest(cores []core) []core {
	var top uint8
	for _, c := range cores {
		top = max(top, c.class)
	}
	return slices.DeleteFunc(cores, func(c core) bool { return c.class < top })
}

// lowestLimit returns the limit of the core that is held back most.
func lowestLimit(cores []core) (float64, error) {
	if len(cores) > 0 {
		lowest := slices.MinFunc(cores, func(a, b core) int { return cmp.Compare(a.limit, b.limit) })
		if lowest.limit > 0 {
			return lowest.limit, nil
		}
	}
	return 0, errors.New("no valid performance limit from Windows")
}

// Sentence starts with a capital.
func Sentence(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func judge[T any](name, about string, f Fact[T], rule func(T) (Level, string, string)) Result {
	if !f.Known {
		return Result{Name: name, About: about, Found: Sentence(cmp.Or(f.Why, "not read"))}
	}
	level, found, advice := rule(f.Value)
	return Result{Name: name, About: about, Level: level, Found: found, Advice: advice}
}

// Commands such as devmgmt.msc work in every language of Windows.
const (
	offAir       = " This interrupts the connection, so do it off air and stop Dante Virtual Soundcard first."
	advancedTab  = " in Device Manager (devmgmt.msc), on the adapter's Advanced tab." + offAir
	powerOptions = "Power Options (powercfg.cpl)"
)

// Judge judges all facts. The README explains the limits and where they come from.
func Judge(f Facts) []Result {
	return slices.Concat(judgeAdapter(f), judgeWindows(f), judgeDante(f))
}

// warnIf is the usual rule: a warning with advice, or fine.
func warnIf(warn bool, fine, found, advice string) (Level, string, string) {
	if warn {
		return Warning, found, advice
	}
	return Good, fine, ""
}

func judgeAdapter(f Facts) []Result {
	return []Result{
		judge("Adapter type", "Dante Virtual Soundcard needs a wired Ethernet connection.",
			f.Medium, func(m Medium) (Level, string, string) {
				switch m {
				case Wired:
					return Good, "Wired Ethernet", ""
				case USB:
					return Warning, "USB Ethernet adapter", "Audinate leaves testing USB adapters to you. Use USB 3.0 or later and run the stress test."
				case WiFi:
					return Bad, "Wi-Fi", "Dante Virtual Soundcard does not support Wi-Fi. Use a wired Ethernet adapter."
				case Bluetooth:
					return Bad, "Bluetooth", "Dante Virtual Soundcard does not support Bluetooth. Use a wired Ethernet adapter."
				}
				return Unknown, "Not a PCI or USB adapter", "Choose the physical adapter. Dante Virtual Soundcard does not work on a network bridge."
			}),
		judge("Link speed", "The speed of the connection between this PC and the switch.",
			f.Speed, func(s Speed) (Level, string, string) {
				found := fmt.Sprintf("%d Mbps", s.Mbit)
				if s.Mbit >= 1000 {
					return Good, strconv.FormatFloat(float64(s.Mbit)/1000, 'f', -1, 64) + " Gbps", ""
				}
				if s.Fixed != "" {
					return Bad, found + ", fixed speed", "Dante Virtual Soundcard requires at least 1 Gbps. Set \"" + s.Fixed + "\" to Auto Negotiation" + advancedTab
				}
				return Bad, found, "Dante Virtual Soundcard requires at least 1 Gbps. Check the cable and the switch port."
			}),
		judge("IP subnet", "Each network adapter needs its own subnet. This checks for overlap with the other active adapters.",
			f.Address, func(a Address) (Level, string, string) {
				return warnIf(len(a.Shared) > 0, a.Subnet.String()+", no overlap with other adapters",
					a.Subnet.String()+", overlaps with: "+strings.Join(a.Shared, ", "),
					"Move each listed adapter to its own subnet, or disable it.")
			}),
		judge("Driver", "Shows whether the adapter has a classic NDIS driver or a newer NetAdapterCx driver.",
			f.Driver, func(d Driver) (Level, string, string) {
				found := fmt.Sprintf("%s %s (%s)", d.File, d.Version, cmp.Or(d.Provider, "unknown maker"))
				return warnIf(d.Cx, found+", NDIS driver", found+", NetAdapterCx driver",
					"This kind of driver gave us late packets on a busy PC. Install the classic NDIS driver from the adapter's maker."+offAir)
			}),
		judge("Flow Control", "With Flow Control, the switch or this PC can pause traffic. According to Audinate, that's a common cause of late audio.",
			f.FlowControl, func(s Setting) (Level, string, string) {
				return warnIf(s.Value != "0", "Disabled", "Enabled", "Set \""+s.Name+"\" to Disabled"+advancedTab)
			}),
		judge("Power-saving options", "Options such as Energy-Efficient Ethernet, Green Ethernet and Gigabit Lite save power by pausing or slowing the network connection. Audinate links Energy-Efficient Ethernet to dropouts.",
			f.Savings, func(all []Setting) (Level, string, string) {
				if len(all) == 0 {
					return Unknown, "No known power-saving options found", ""
				}
				var on []string
				for _, s := range all {
					if s.Value != "0" {
						on = append(on, s.Name)
					}
				}
				return warnIf(len(on) > 0, "Disabled", "Enabled: "+strings.Join(on, ", "), "Set each of these to Disabled"+advancedTab)
			}),
		judge("Power Management", "Windows can turn off a network adapter to save power. Audinate advises against this for Dante. Not every adapter has a Power Management tab.",
			f.PowerOff, func(allowed bool) (Level, string, string) {
				return warnIf(allowed, "Windows cannot turn off this adapter to save power", "Windows can turn off this adapter to save power",
					"In Device Manager (devmgmt.msc), open the adapter's Power Management tab and clear \"Allow the computer to turn off this device to save power\"."+offAir)
			}),
		judge("Packet errors", "Counts packet errors and discarded packets, sent and received.",
			f.Drops, func(d Drops) (Level, string, string) {
				found := fmt.Sprintf("%d discarded, %d with errors since the adapter started", d.Discards, d.Errors)
				if d.New > 0 {
					return Warning, fmt.Sprintf("%s. %d during this check", found, d.New),
						"Check the cable, the switch port and the driver. If packets are discarded, a higher Receive Buffers value can help."
				}
				return warnIf(d.Discards+d.Errors > 0, found, found, "Run the check again later to see if these counts rise.")
			}),
	}
}

func judgeWindows(f Facts) []Result {
	return []Result{
		judge("Power plan", "The minimum processor state sets how far Windows can slow down the processor when this PC is plugged in. Power mode in Settings is a different setting.",
			f.Plan, func(p Plan) (Level, string, string) {
				found := fmt.Sprintf("%s, minimum processor state %d%%", cmp.Or(p.Name, "Unnamed plan"), p.Minimum)
				return warnIf(p.Minimum < 100, found, found, "In "+powerOptions+", choose High performance, or set Minimum processor state to 100%.")
			}),
		judge("Sleep", "The sleep and hibernate timers when this PC is plugged in.",
			f.Sleep, func(s Sleep) (Level, string, string) {
				var after []string
				if s.Standby > 0 {
					after = append(after, "Sleep after "+Duration(s.Standby))
				}
				if s.Hibernate > 0 {
					after = append(after, "Hibernate after "+Duration(s.Hibernate))
				}
				return warnIf(len(after) > 0, "Never", strings.Join(after, ", "),
					"Dante stops when this PC sleeps. In "+powerOptions+", set Sleep after and Hibernate after to Never.")
			}),
		judge("Fast startup", "With fast startup, Windows saves part of its state at shutdown and loads it at the next start. According to Audinate, that can affect the Dante clock.",
			f.FastBoot, func(on bool) (Level, string, string) {
				return warnIf(on, "Off", "On",
					"In "+powerOptions+", open \"Choose what the power buttons do\", then \"Change settings that are currently unavailable\", and clear \"Turn on fast startup\".")
			}),
		judge("Processor performance limit", "How fast the processor can run right now, compared with its rated speed. The percentage is the lowest of all cores. If the processor has fast and efficient cores, only the fast ones count. Below 100%, power or heat is usually holding it back.",
			f.CPULimit, func(limit float64) (Level, string, string) {
				return warnIf(limit < 99.5, "No limit", fmt.Sprintf("Limited to %.0f%%", limit),
					"Run the stress test to check for late packets under load.")
			}),
		judgeDeepSleep(f),
		judge("Network throttling", "Windows can limit network traffic while a program plays audio. That can delay Dante audio.",
			f.Throttle, func(on bool) (Level, string, string) {
				return warnIf(on, "Off", "On", "Let Dante Virtual Soundcard manage network throttling when it offers to, then restart this PC.")
			}),
	}
}

// judgeDeepSleep only warns if packets are late or close to it too: many PCs use deep sleep without
// a problem.
func judgeDeepSleep(f Facts) Result {
	r := judge("Processor sleep states", "A processor with nothing to do goes to sleep. Waking up from deep sleep (C2 or deeper) takes time, and that can delay audio. It's only a problem if packets are late or close to it.",
		f.DeepSleep, func(deep float64) (Level, string, string) {
			found := fmt.Sprintf("In deep sleep %.0f%% of the time at the start", deep)
			s := f.Network.Value
			level, _, _ := judgeFlows(s)
			switch {
			case deep < 1 && f.Plan.Value.NoDeep:
				return Good, "Little or no deep sleep at the start, limited by the power plan", ""
			case deep < 1:
				return Good, "Little or no deep sleep at the start", ""
			case level >= Warning:
				return Warning, found + ", and packets are late or close to it",
					"Turn off C-states in the BIOS. If you can't, turn off all processor sleep states in Windows as a test: run \"powercfg /setacvalueindex scheme_current sub_processor IDLEDISABLE 1\" and then \"powercfg /setactive scheme_current\". Then run a watch while this PC does nothing. The processor uses more power and gets warmer. To undo it, run the same commands with IDLEDISABLE 0."
			case level == Good && len(s.Flows) > 0:
				return Good, found + ", no late packets measured while listening", ""
			}
			return Unknown, found + ", latency not fully measured", explain("", s.Missing)
		})
	r.Live = f.DeepSleep.Known
	return r
}

func judgeDante(f Facts) []Result {
	devices := judge("Dante devices", "Shows whether status messages from other Dante devices reach this PC. The percentage is the lowest of all devices.", f.Network, judgeDevices)
	latency := judge("Latency", "Receivers report how long audio packets take to arrive. Late packets can cause dropouts. Compare with the Latency tab in Dante Controller.", f.Network, judgeLatency)
	devices.Live, latency.Live = true, true
	latency.Flows, latency.Symptom = f.Network.Value.Flows, !silent(f.Network.Value)
	return []Result{
		judge("Dante Virtual Soundcard", "Only checks if the services dvs.manager and DanteDiscovery are running.",
			f.Soundcard, func(stopped []string) (Level, string, string) {
				if len(stopped) > 0 {
					return Bad, "Not running: " + strings.Join(stopped, ", "), "Start these services in Services (services.msc), or restart this PC."
				}
				return Good, "Services running", ""
			}),
		devices, latency,
	}
}

func judgeDevices(s dante.Snapshot) (Level, string, string) {
	var outside []string
	worst := dante.Device{Received: 100}
	for _, d := range s.Devices {
		if d.Outside {
			outside = append(outside, d.Name+" ("+d.Address+")")
		}
		if d.Received < worst.Received {
			worst = d
		}
	}
	found := fmt.Sprintf("%s, %d%% of status messages received", count(len(s.Devices), "other device", "other devices"), int(worst.Received))
	switch {
	case len(outside) > 0:
		return Bad, found + ", in another subnet: " + strings.Join(outside, ", "),
			"Dante devices have to be in the same subnet. Set them all to get an IP address automatically."
	case worst.Received < 90:
		return Warning, found, "Some status messages from " + worst.Name + " are missing or late. Check the cable and the switch."
	case s.ListenFailed:
		return Unknown, s.Missing, ""
	case len(s.Devices) == 0 && len(s.FewMessages) == 0:
		return Unknown, "No status messages from other Dante devices", "If other devices are on, check the cable, and check that the switch passes multicast."
	case len(s.FewMessages) > 0:
		return Unknown, "Too few recent status messages from " + strings.Join(s.FewMessages, ", "), ""
	}
	return Good, found, ""
}

// Timing judges new late packets, and how much of the latency setting was used, in percent.
// Problems count even if the measurement is not complete, but then it is never good.
func Timing(late uint32, used float64, complete bool) Level {
	switch {
	case late > 0 || used >= 100:
		return Bad
	case used >= 50:
		return Warning
	case !complete:
		return Unknown
	}
	return Good
}

func newLate(flows []dante.Flow) (late uint32) {
	for _, f := range flows {
		late += f.NewLate
	}
	return late
}

// judgeFlows judges the flows of this PC.
func judgeFlows(s dante.Snapshot) (level Level, found, advice string) {
	var worst dante.Flow
	var unset time.Duration // the peak of the flows with an unknown setting
	for _, f := range s.Flows {
		if f.Limit == 0 {
			unset = max(unset, f.Peak)
		} else if f.Used() > worst.Used() {
			worst = f
		}
	}
	late := newLate(s.Flows)
	if worst.Peak > 0 { // rounded down, so the number fits the color
		found = fmt.Sprintf("peak latency up to %d%% of the latency setting (%s), ", int(worst.Used()), Milliseconds(worst.Peak))
	}
	if unset > 0 {
		found += "peak latency up to " + Milliseconds(unset) + " with an unknown latency setting, "
	}
	found = Sentence(cmp.Or(found, "no latency measured, ") + count(int(late), "new late packet", "new late packets") + " reported")
	switch level = Timing(late, worst.Used(), s.Missing == ""); level {
	case Bad:
		advice = "Audio may drop out."
	case Warning:
		advice = "dantecheck warns from 50% of the latency setting."
	}
	return level, found, advice
}

// explain adds what is missing to the advice.
func explain(advice, missing string) string {
	if missing == "" {
		return advice
	}
	return strings.TrimSpace(advice + " " + missing + ".")
}

// silent is true if Dante on this PC has stopped sending status messages.
func silent(s dante.Snapshot) bool { return !s.ListenFailed && !s.Heard.IsZero() && !s.Up }

func judgeLatency(s dante.Snapshot) (Level, string, string) {
	switch {
	case silent(s):
		return Bad, s.Missing, "If this continues, restart the service dvs.manager."
	case len(s.Flows) == 0:
		return Unknown, s.Missing, ""
	}
	level, found, advice := judgeFlows(s)
	var earlier uint32
	for _, f := range s.Flows {
		earlier += f.Late // also after an interruption
	}
	if level < Warning && earlier > 0 {
		level, advice = Warning, "Receivers counted "+count(int(earlier), "late packet", "late packets")+" earlier. Run a watch, or use --duration 5h, to see if more come in."
	}
	return level, count(len(s.Flows), "flow", "flows") + ". " + found, explain(advice, s.Missing)
}

// Milliseconds writes a short time, such as "2.1 ms".
func Milliseconds(d time.Duration) string {
	return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond))
}

// Duration writes a long time, such as "1 h 30 min".
func Duration(d time.Duration) string {
	return strings.NewReplacer("h0m0s", " h", "m0s", " min", "h", " h ", "m", " min ", "s", " s").Replace(d.Round(time.Second).String())
}

func count(n int, one, more string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + more
}
