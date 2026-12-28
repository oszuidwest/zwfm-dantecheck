# dantecheck

Checks whether a Windows PC is ready for Dante audio, for example with Dante Virtual Soundcard. It is one `.exe` with its own window. There is nothing to install.

dantecheck only reads and listens. It never changes a setting on the PC or on the Dante network, and it does not receive audio.

## Use

1. Download the `.exe` from the [latest release](https://github.com/oszuidwest/zwfm-dantecheck/releases/latest) and double-click it.
2. If there is an adapter named `Dante`, the check starts by itself. Otherwise, choose the network adapter used for Dante and click **Run check**.
3. After 15 seconds the list is complete, with what to fix at the top. Click **Show** to see the checks that are OK, or the question mark behind a name to read what it means.

| Verdict | Meaning |
| --- | --- |
| OK | measured, and fine |
| Unknown | could not be measured; this never counts as fine |
| Warning | works, but there is a weak spot |
| Problem | something is wrong |

If Windows asks for network access, allow it. Otherwise dantecheck may not hear the other devices.

The program is not signed. If Windows shows "Windows protected your PC", click **More info** and then **Run anyway**. If AppLocker blocks it, ask your administrator to put it in `C:\Program Files`. dantecheck does not ask for administrator rights.

The window needs WebView2, which is part of Windows 11. Without it, the page opens in the browser.

### Watch

**Start watch** keeps listening until you click **Stop**, for at most 7 days. Use it for problems that come and go. It lists late packets, missing status messages, and gaps in the measurement, for example because the PC was asleep. Compare the times with Event Viewer to find the cause.

The report is saved in `C:\ProgramData\dantecheck`, so it survives a restart. dantecheck does not send it anywhere and does not delete old reports.

### Stress test

**Never run the stress test while on air or recording.** It loads the processor, memory and disk for about 5 minutes, and checks for late packets. Audio may drop out. It covers full load, short bursts, memory, disk and starting programs. In the window, it starts only after you confirm that the PC is off air, and by default it stops at the first late packet to or from the PC.

### Command line

The download has the version in its name. Rename it to `dantecheck.exe` first.

```
.\dantecheck.exe --text --adapter Dante
```

| Option | Meaning |
| --- | --- |
| `--adapter Dante` | name of the network adapter used for Dante |
| `--duration 15s` | how long to listen |
| `--text` | print the results instead of opening a window |
| `--stress` | with `--text`: run the whole stress test after the check, without asking |

## What it checks

| Check | Not OK when | Source |
| --- | --- | --- |
| Adapter type | Wi-Fi or Bluetooth (problem), USB (warning) | [Audinate][requirements] |
| Link speed | below 1 Gbps (problem) | [Audinate][requirements] |
| IP subnet | another active adapter is in the same subnet | [Audinate][ip] |
| Driver | the driver uses NetAdapterCx | own measurement, see below |
| Flow Control | on | [Audinate][tuning] |
| Power-saving options | Energy-Efficient Ethernet or a similar option is on | [Audinate][eee], [Microsoft][power], [Intel][intel] |
| Power Management | Windows can turn off the adapter to save power | [Audinate][eee] |
| Packet errors | the adapter counted discarded or damaged packets | [Microsoft][counters] |
| Power plan | the processor may slow down on AC power | [Audinate][tuning] |
| Sleep | on AC power, Windows goes to sleep or hibernates by itself | [Audinate][tuning] |
| Fast startup | on | [Audinate][tuning] |
| Processor performance limit | something in the PC, such as heat or power, limits the processor | own measurement, see below |
| Network throttling | Windows limits network traffic while audio plays | [Audinate][throttling] |
| Dante Virtual Soundcard | its services are not running (problem) | |
| Dante devices | a device is in another subnet (problem), or more than 10% of its status messages are missing or late | |
| Latency | new late packets, a peak latency at or above the latency setting, or no more status messages from this PC (problem); a peak latency from 50% to below 100%, or earlier late packets (warning) | |

**Driver.** A classic NDIS driver handles packets with priority. With NetAdapterCx, a normal Windows thread can do that work, and it has to wait when the processor is busy. On one of our PCs this made packets late, and the classic driver of the same maker solved it.

**Processor performance limit.** Some small PCs slow down the processor to stay within a limit for power or heat. That leaves less room for audio when the PC is busy.

**Not judged.** Interrupt moderation, receive buffers and jumbo frames have no fixed requirement. The clock is not checked, because Dante Virtual Soundcard needs those ports itself. Switches are not checked either.

## How it measures latency

Dante devices multicast a few status messages per second (UDP 8708). Some of those carry the latency and the number of late packets of each flow that the device receives. dantecheck listens to them, and asks the devices for their names, subscriptions and latency settings.

Those questions go out through one function, `send` in [`internal/dante/send.go`](internal/dante/send.go). It passes one fixed mDNS question and a fixed list of read requests, and refuses everything else. Tests check that, and look for any other way out.

This part of Dante is not documented. The knowledge comes from [network-audio-controller](https://github.com/chris-ritsen/network-audio-controller) and from our own measurements, so a new Dante version can change it. What dantecheck cannot read stays Unknown.

## Development

```
go test ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build .
```

The tests use simulated devices, so no Dante network is needed. On other systems than Windows, the program prints the address of the page and the Windows checks stay unknown.

To release, push a tag such as `v0.0.1`.

## License

[MIT](LICENSE.md). The libraries in the program have [their own licenses](THIRD-PARTY.md). This project is not affiliated with Audinate. Dante is a trademark of Audinate Pty Ltd.

[requirements]: https://dev.audinate.com/GA/dvs/userguide/webhelp/content/minimum_system_requirements.htm
[ip]: https://dev.audinate.com/GA/dante-controller/userguide/webhelp/content/troubleshooting_dante_ip_address_configuration.htm
[tuning]: https://support.getdante.com/hc/en-gb/articles/5508266805407-How-can-I-tune-a-Windows-PC-for-best-audio-performance
[eee]: https://support.getdante.com/hc/en-gb/articles/6675359127583-Energy-Efficient-Ethernet-EEE-on-Windows-and-intermittent-Dante-Virtual-Soundcard-dropouts-and-Dante-Controller-discovery-issues
[throttling]: https://support.getdante.com/hc/en-gb/articles/5508293166367-What-is-Network-Throttling
[power]: https://learn.microsoft.com/en-us/windows-hardware/drivers/network/standardized-inf-keywords-for-power-management
[counters]: https://learn.microsoft.com/en-us/windows/win32/api/netioapi/ns-netioapi-mib_if_row2
[intel]: https://edc.intel.com/content/www/us/en/design/products/ethernet/adapters-and-devices-user-guide/other-power-options
