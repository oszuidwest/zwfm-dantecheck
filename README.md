# dantecheck

Checks whether a Windows PC is ready for Dante audio, for example with Dante Virtual Soundcard. It's a single `.exe` that runs without installing.

It only reads settings and listens to the Dante network. It doesn't receive audio.

## Use

1. Download the `.exe` from the [latest release](https://github.com/oszuidwest/zwfm-dantecheck/releases/latest) and double-click it.
2. If there is an adapter named `Dante`, the check starts by itself. Otherwise, choose the network adapter used for Dante and click **Run check**.
3. The check takes 15 seconds. Problems are at the top of the list. Click a row for details and advice.

| Verdict | Meaning |
| --- | --- |
| OK | measured, and fine |
| Unknown | couldn't be measured, so it doesn't count as OK |
| Warning | possible problem |
| Problem | something is wrong |

Allow network access if Windows asks for it, or dantecheck may not hear the other devices.

The program is not signed. If Windows shows "Windows protected your PC", click **More info** and then **Run anyway**. If AppLocker blocks it, ask your administrator to put it in `C:\Program Files`. dantecheck does not ask for administrator rights.

### Watch

**Watch** keeps listening until you click **Stop**, for at most 7 days. It's meant for problems that come and go. It lists late packets, devices whose status messages stop for 10 seconds or more, and gaps in the measurement, for example because the PC was asleep. Compare the times with Event Viewer to see what Windows was doing.

Reports are saved only on the PC, in `C:\ProgramData\dantecheck`. Old reports stay there.

### Stress test

The stress test loads the processor, memory and disk for about 5 minutes and checks for late packets. Audio may drop out, so don't run it on air or during a recording. It covers full load, short bursts, memory, disk and starting programs. The window first asks if the PC is off air, and whether to stop at the first late packet to or from the PC.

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
| IP subnet | another active adapter has an overlapping subnet | [Audinate][ip] |
| Driver | the driver uses NetAdapterCx | own measurement, see below |
| Flow Control | on | [Audinate][tuning] |
| Power-saving options | Energy-Efficient Ethernet or a similar option is on | [Audinate][eee], [Microsoft][power], [Intel][intel] |
| Power Management | Windows can turn off the adapter to save power | [Audinate][eee] |
| Packet errors | the adapter counted discarded or damaged packets | [Microsoft][counters] |
| Power plan | the processor may slow down on AC power | [Audinate][tuning] |
| Sleep | on AC power, Windows goes to sleep or hibernates by itself | [Audinate][tuning] |
| Fast startup | on | [Audinate][tuning] |
| Processor performance limit | something in the PC, such as heat or power, limits the processor | own measurement, see below |
| Processor sleep states | the processor is in deep sleep 1% of the time or more, and packets to or from this PC are late or close to it | own measurement, see below |
| Network throttling | Windows limits network traffic while audio plays | [Audinate][throttling] |
| Dante Virtual Soundcard | its services are not running (problem) | |
| Dante devices | a device is in another subnet (problem), or more than 10% of its status messages are missing or late | |
| Latency | new late packets, a peak latency at or above the latency setting, or no more status messages from this PC (problem); a peak latency from 50% to below 100%, or earlier late packets (warning) | |

A classic NDIS driver handles packets with priority. With NetAdapterCx, a normal Windows thread can do that work, and it has to wait when the processor is busy. One of our PCs had late packets because of this. The classic driver from the same maker fixed it.

Some small PCs slow down the processor to stay within a limit for power or heat. That leaves less room for audio when the PC is busy. dantecheck shows the limit of the core that is held back most. If a processor has both fast and efficient cores, only the fast ones count. Windows compares all cores with the fast ones, so the efficient cores can stay below 100% when nothing is wrong.

A processor with nothing to do goes to sleep. Waking up from deep sleep (C2 or deeper) takes time, and that can delay audio. It happens mostly when the PC does very little, so the stress test may not find it. On one of our PCs, turning off all sleep states removed almost all pauses of more than 5 ms. Allowing only the lightest state (C1) helped just a little. Another PC uses deep sleep without late packets, so deep sleep alone is not a warning. dantecheck measures the deep sleep for one second, at the start of a check.

dantecheck leaves out interrupt moderation, receive buffers and jumbo frames, because there is no fixed requirement for them. It also leaves out switches. The clock isn't checked because Dante Virtual Soundcard needs those ports itself.

## How it measures latency

Dante devices multicast a few status messages per second (UDP 8708). Some of those carry the latency and the number of late packets of each flow that the device receives. dantecheck listens to them, and asks the devices for their names, subscriptions and latency settings.

All those questions go through `send` in [`internal/dante/send.go`](internal/dante/send.go), which only allows one fixed mDNS question and a fixed list of read requests. Tests check this, and look for other code that sends.

This part of Dante is undocumented and may change. We worked it out with [network-audio-controller](https://github.com/chris-ritsen/network-audio-controller) and our own measurements. What dantecheck can't read stays Unknown.

## Development

```
go test ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build .
```

The tests use simulated devices, so no Dante network is needed. On other systems than Windows, only `--text` works, and the Windows checks stay unknown.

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
