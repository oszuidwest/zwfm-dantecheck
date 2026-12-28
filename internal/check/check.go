// Package check judges whether a Windows PC is ready for Dante. It only reads.
package check

import (
	"cmp"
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

// Level is a verdict. The zero value is unknown: what we do not know never turns green.
type Level int

// All verdicts.
const (
	Unknown Level = iota
	Good
	Warning
	Bad
)

func (l Level) String() string { return [...]string{"Unknown", "OK", "Warning", "Problem"}[l] }

// weight puts unknown between good and warning.
func (l Level) weight() int { return [...]int{1, 0, 2, 3}[l] }

// Result is one row of the report.
type Result struct {
	Group  string // empty in the stress test
	Name   string
	About  string // explanation behind the question mark; empty in the stress test
	Level  Level
	Found  string
	Advice string

	Live  bool         // can still change while listening
	Flows []dante.Flow // the flows behind this row
}

// Worst returns the most serious verdict. Without results that is unknown.
func Worst(results []Result) Level {
	if len(results) == 0 {
		return Unknown
	}
	return slices.MaxFunc(results, func(a, b Result) int { return cmp.Compare(a.Level.weight(), b.Level.weight()) }).Level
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
}

// Sleep is how long Windows waits before it sleeps when plugged in. Zero is never.
type Sleep struct{ Standby, Hibernate time.Duration }

// Soundcard is the installation of Dante Virtual Soundcard.
type Soundcard struct {
	Version string
	Stopped []string // services that should run but do not
}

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

	Plan     Fact[Plan]
	Sleep    Fact[Sleep]
	FastBoot Fact[bool]
	CPULimit Fact[float64] // how fast the processor can run now, in percent
	Throttle Fact[bool]    // Windows limits network traffic while audio plays

	Soundcard Fact[Soundcard]
	Network   Fact[dante.Snapshot]
}

// Recount reads the counters of the adapter again and adds up what is new.
func (f *Facts) Recount(ifi net.Interface) {
	before := f.Drops
	f.Drops = From(readDrops(ifi))
	f.Drops.Value.New = before.Value.New // also if the adapter is gone for a moment
	if before.Known && f.Drops.Known {
		f.Drops.Value.New += before.Value.until(f.Drops.Value)
	}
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
		return Address{}, fmt.Errorf("list the network adapters: %w", err)
	}
	found := Address{Subnet: a.Subnet}
	for _, ifi := range all {
		if ifi.Index == a.Index || ifi.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			return Address{}, fmt.Errorf("read the addresses of %q: %w", ifi.Name, err)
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
	offAir       = " Do this off air and stop Dante Virtual Soundcard first, because the network connection drops."
	advancedTab  = " in Device Manager (devmgmt.msc), on the adapter's Advanced tab." + offAir
	powerOptions = "Power Options (powercfg.cpl)"
)

// Judge judges all facts. The README explains the limits and where they come from.
func Judge(f Facts) []Result {
	return slices.Concat(judgeAdapter(f), judgeWindows(f), judgeDante(f))
}

func judgeAdapter(f Facts) []Result {
	return group("Network adapter",
		judge("Adapter type", "Dante Virtual Soundcard needs a wired Ethernet connection.",
			f.Medium, func(m Medium) (Level, string, string) {
				switch m {
				case Wired:
					return Good, "Wired Ethernet", ""
				case USB:
					return Warning, "USB Ethernet adapter", "Audinate leaves it to you to test a USB adapter. Use at least USB 3.0 and run the stress test."
				case WiFi:
					return Bad, "Wi-Fi", "Dante Virtual Soundcard does not support Wi-Fi. Use a wired Ethernet adapter."
				case Bluetooth:
					return Bad, "Bluetooth", "Dante Virtual Soundcard does not support Bluetooth. Use a wired Ethernet adapter."
				}
				return Unknown, "Not a standard wired adapter", "Dante Virtual Soundcard does not work on a network bridge. Choose the physical adapter."
			}),
		judge("Link speed", "The speed of the connection between this PC and the switch.",
			f.Speed, func(s Speed) (Level, string, string) {
				found := fmt.Sprintf("%d Mbps", s.Mbit)
				if s.Mbit >= 1000 {
					return Good, strconv.FormatFloat(float64(s.Mbit)/1000, 'f', -1, 64) + " Gbps", ""
				}
				if s.Fixed != "" {
					return Bad, found + ", set by hand", "Dante Virtual Soundcard requires at least 1 Gbps. Set \"" + s.Fixed + "\" to Auto Negotiation" + advancedTab
				}
				return Bad, found, "Dante Virtual Soundcard requires at least 1 Gbps. Check the cable and the switch port."
			}),
		judge("IP subnet", "Each network adapter needs its own subnet. This checks whether another active adapter overlaps with it.",
			f.Address, func(a Address) (Level, string, string) {
				if len(a.Shared) > 0 {
					return Warning, a.Subnet.String() + ", overlaps with: " + strings.Join(a.Shared, ", "),
						"Overlapping subnets cause problems for Dante. Move the other adapter to another subnet, or disable it."
				}
				return Good, a.Subnet.String() + ", no overlap with other adapters", ""
			}),
		judge("Driver", "Network drivers come in two kinds: classic NDIS drivers and newer NetAdapterCx drivers. In our own test a NetAdapterCx driver delivered audio late when the processor was busy.",
			f.Driver, func(d Driver) (Level, string, string) {
				found := fmt.Sprintf("%s %s (%s)", d.File, d.Version, cmp.Or(d.Provider, "unknown maker"))
				if d.Cx {
					return Warning, found + ", NetAdapterCx driver",
						"In our test this kind of driver delivered audio late on a busy PC. Install the classic NDIS driver from the adapter's maker." + offAir
				}
				return Good, found + ", NDIS driver", ""
			}),
		judge("Flow Control", "Lets the switch or the PC pause traffic for a moment. Audinate names it as a common cause of late audio.",
			f.FlowControl, func(s Setting) (Level, string, string) {
				if s.Value != "0" {
					return Warning, "Enabled", "Set \"" + s.Name + "\" to Disabled" + advancedTab
				}
				return Good, "Disabled", ""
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
				if len(on) > 0 {
					return Warning, "Enabled: " + strings.Join(on, ", "), "Set each of these to Disabled" + advancedTab
				}
				return Good, "Disabled", ""
			}),
		judge("Power Management", "Windows can switch off a network adapter to save power. Audinate advises against this for Dante. Not every adapter has this tab.",
			f.PowerOff, func(allowed bool) (Level, string, string) {
				if allowed {
					return Warning, "Windows can turn off this adapter to save power",
						"In Device Manager (devmgmt.msc), open the adapter's Power Management tab and clear \"Allow the computer to turn off this device to save power\"." + offAir
				}
				return Good, "Windows cannot turn off this adapter to save power", ""
			}),
		judge("Packet errors", "Counts packets that this adapter discarded or that had errors, sent and received.",
			f.Drops, func(d Drops) (Level, string, string) {
				found := fmt.Sprintf("%d discarded, %d with errors since the adapter started", d.Discards, d.Errors)
				switch {
				case d.New > 0:
					return Warning, fmt.Sprintf("%s, %d during this check", found, d.New),
						"Check the cable, the switch port and the driver. If packets are discarded, a higher Receive Buffers value can help."
				case d.Discards+d.Errors > 0:
					return Warning, found, "Run the check again later to see if these counts rise."
				}
				return Good, found, ""
			}),
	)
}

func judgeWindows(f Facts) []Result {
	return group("Windows",
		judge("Power plan", "The minimum processor state sets how far Windows can slow down the processor when the PC is plugged in. This is not the Power mode in Settings.",
			f.Plan, func(p Plan) (Level, string, string) {
				found := fmt.Sprintf("%s, minimum processor state %d%%", cmp.Or(p.Name, "Unnamed plan"), p.Minimum)
				if p.Minimum < 100 {
					return Warning, found, "In " + powerOptions + ", choose High performance, or set Minimum processor state to 100%."
				}
				return Good, found, ""
			}),
		judge("Sleep", "Checks the sleep and hibernate timers for when the PC is plugged in.",
			f.Sleep, func(s Sleep) (Level, string, string) {
				var after []string
				if s.Standby > 0 {
					after = append(after, "Sleep after "+Duration(s.Standby))
				}
				if s.Hibernate > 0 {
					after = append(after, "Hibernate after "+Duration(s.Hibernate))
				}
				if len(after) > 0 {
					return Warning, strings.Join(after, ", "), "Dante stops when the PC sleeps. In " + powerOptions + ", set Sleep after and Hibernate after to Never."
				}
				return Good, "Never", ""
			}),
		judge("Fast startup", "With fast startup, Windows does not start completely fresh after a shutdown. Audinate says this can interfere with Dante's clock.",
			f.FastBoot, func(on bool) (Level, string, string) {
				if on {
					return Warning, "On", "In " + powerOptions + ", open \"Choose what the power buttons do\", then \"Change settings that are currently unavailable\", and clear \"Turn on fast startup\"."
				}
				return Good, "Off", ""
			}),
		judge("Processor performance limit", "How much of its rated speed the processor can reach now, according to Windows. Below 100% usually means a power or heat limit in the PC itself.",
			f.CPULimit, func(limit float64) (Level, string, string) {
				if limit < 99.5 {
					return Warning, fmt.Sprintf("Limited to %.0f%%", limit),
						"The PC has less headroom than its processor suggests. Run the stress test to check Dante under load."
				}
				return Good, "No limit", ""
			}),
		judge("Network throttling", "Windows can limit network traffic while a program plays audio. That can delay Dante audio.",
			f.Throttle, func(on bool) (Level, string, string) {
				if on {
					return Warning, "On", "Dante Virtual Soundcard offers to manage network throttling. Accept that, then restart the PC."
				}
				return Good, "Off", ""
			}),
	)
}

func judgeDante(f Facts) []Result {
	devices := judge("Dante devices", "Checks whether status messages from other Dante devices reach this PC. The percentage is for the device that does worst.", f.Network, judgeDevices)
	latency := judge("Latency", "Receivers report how long audio packets take to arrive. Late packets can cause dropouts. Compare with the Latency tab in Dante Controller.", f.Network, judgeLatency)
	devices.Live, latency.Live, latency.Flows = true, true, f.Network.Value.Flows
	return group("Dante",
		judge("Dante Virtual Soundcard", "Checks whether the services dvs.manager and DanteDiscovery are running. It does not check whether audio is playing.",
			f.Soundcard, func(s Soundcard) (Level, string, string) {
				found := "Version " + cmp.Or(s.Version, "unknown")
				if len(s.Stopped) > 0 {
					return Bad, found + ", not running: " + strings.Join(s.Stopped, ", "), "Start the listed services in Services (services.msc) or restart the PC."
				}
				return Good, found + ", services running", ""
			}),
		devices, latency,
	)
}

func group(name string, results ...Result) []Result {
	for i := range results {
		results[i].Group = name
	}
	return results
}

func judgeDevices(s dante.Snapshot) (Level, string, string) {
	if len(s.Devices) == 0 && len(s.FewMessages) == 0 {
		return Unknown, "No other Dante devices heard",
			"If other devices are on, check the cable and whether the switch passes multicast."
	}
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
			"All Dante devices must be in the same subnet. Let every device obtain its IP address automatically."
	case worst.Received < 90:
		return Warning, found, "Messages from " + worst.Name + " seem to get lost. Check the cable and the switch."
	case len(s.FewMessages) > 0:
		return Unknown, "Too few recent status messages from " + strings.Join(s.FewMessages, ", "), ""
	}
	return Good, found, ""
}

// Timing judges new late packets, and how much of the latency setting was used, in percent.
func Timing(late uint32, share float64) Level {
	switch {
	case late > 0 || share >= 100:
		return Bad
	case share >= 50:
		return Warning
	}
	return Good
}

func judgeLatency(s dante.Snapshot) (Level, string, string) {
	if s.Heard.IsZero() {
		return Unknown, "No Dante status messages heard from this PC", ""
	}
	if !s.Up {
		return Bad, "No recent Dante status messages heard from this PC", "Restart the service dvs.manager if needed."
	}
	if len(s.Flows) == 0 {
		return Unknown, "No audio flows detected for this PC", ""
	}
	var late, total uint32
	missing := !s.Complete
	for _, f := range s.Flows {
		late += f.NewLate
		if f.Counted {
			total += f.Late
		} else {
			missing = true
		}
	}
	peak, share := highest(s.Flows)
	found := count(len(s.Flows), "flow", "flows") + ", " + timingText(peak, share, late, missing)
	if !s.Complete {
		found += " (some flows from this PC may be missing)"
	}
	switch timing := Timing(late, share.Value); {
	case timing == Bad:
		return Bad, found, "Late packets were reported or latency reached the limit. Audio may drop out."
	case timing == Warning:
		return Warning, found, "At most half of the latency setting is left as headroom."
	case total > 0:
		return Warning, found, "The counters show " + count(int(total), "late packet", "late packets") + ". Click Start watch, or use --duration 5h, to see if the number rises."
	case !share.Known:
		return Unknown, found, share.Why
	case missing:
		return Unknown, found, ""
	}
	return Good, found, ""
}

// highest returns the latency of the flow with the least headroom, and its share of the latency
// setting, in percent. If a setting is not known, it returns the highest latency of all.
func highest(flows []dante.Flow) (peak time.Duration, share Fact[float64]) {
	var absolute time.Duration
	unknown := false
	for _, f := range flows {
		absolute = max(absolute, f.Peak)
		if f.Limit == 0 {
			unknown = unknown || f.Peak > 0
		} else if part := 100 * float64(f.Peak) / float64(f.Limit); part > share.Value {
			peak, share.Value = f.Peak, part
		}
	}
	switch {
	case absolute == 0:
		share.Why = "No latency measured yet."
	case unknown:
		peak, share.Why = absolute, "The latency setting could not be read."
	default:
		share.Known = true
	}
	return peak, share
}

// Milliseconds writes a short time, such as "2.1 ms".
func Milliseconds(d time.Duration) string {
	return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond))
}

// Duration writes a long time, such as "1 h 30 min".
func Duration(d time.Duration) string {
	return strings.NewReplacer("h0m0s", " h", "m0s", " min", "h", " h ", "m", " min ", "s", " s").Replace(d.Round(time.Second).String())
}

func timingText(peak time.Duration, share Fact[float64], late uint32, missing bool) string {
	text := "peak latency unknown"
	if share.Known {
		text = fmt.Sprintf("up to %d%% of the latency setting (%s)", int(share.Value), Milliseconds(peak)) // rounded down, so the number fits the color
	} else if peak > 0 {
		text = "peak latency " + Milliseconds(peak)
	}
	if missing && late == 0 {
		return text + ", new late packets unknown"
	}
	news := count(int(late), "new late packet", "new late packets")
	if missing {
		news = "at least " + news
	}
	return text + ", " + news
}

func count(n int, one, more string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + more
}
