# Hardware: wiring, inventory, measured timings

Source of truth for physical wiring and timings (docs/spec.md section 3 points here). All numbers
were measured on 2026-12-02 on the agent host (Lenovo IdeaPad 3, Ubuntu 24.04, kernel 6.17).

## Inventory and hub ports

UUGear MEGA4, uhubctl location **`3-4`** (USB2 side, VIA Labs 2109:2817, `ppps` = per-port power
switching). Only the USB2 side enumerates on this host; the USB3 side (2109:0817) is not present.
Verified against sysfs (`/sys/bus/usb/devices/3-4.N`) and `uhubctl -l 3-4`.

| ID | Port | Device | USB id | by-id path |
|---|---|---|---|---|
| esp-01 | 1 | ESP32-S3 DevKitC-1 N16R8 (COM port, CH343 bridge) | 1a86:55d3 | `/dev/serial/by-id/usb-1a86_USB_Single_Serial_5C4C183574-if00` |
| esp-02 | 2 | ESP32-S3 DevKitC-1 N16R8 | 1a86:55d3 | `/dev/serial/by-id/usb-1a86_USB_Single_Serial_5C4C165832-if00` |
| esp-03 | 3 | ESP32-S3 DevKitC-1 N16R8 | 1a86:55d3 | `/dev/serial/by-id/usb-1a86_USB_Single_Serial_5C4C184395-if00` |
| pi-01 | 4 | Raspberry Pi Zero W, Raspbian 13 (Trixie) 32-bit Lite, armv6l | 0525:a4a7 (g_serial gadget) | `/dev/serial/by-id/usb-fleetd_pi-01_pi01-if00` (verified) |

The ESP32 boards run `firmware/golden` (line-oriented PING/PONG, HANG, RGB LED).

## Pi details

- SSH: `ssh pi-01` via `~/.ssh/config` (`HostName pizero01.local`, `User fleet`,
  `IdentityFile ~/.ssh/id_ed25519`, `BatchMode yes`, `ConnectTimeout 5`). The Pi is on a phone
  hotspot, so its IP changes: always the mDNS hostname. The agent host must be on the same network.
- sudoers on the Pi: `fleet` has `(root) NOPASSWD: /usr/sbin/reboot, /usr/sbin/poweroff,
  /usr/local/sbin/fleet-*` (plus normal password sudo).
- Storage: one 29.2 GB SD card, `mmcblk0p1` 512 MB vfat `/boot/firmware`, `mmcblk0p2` ext4 root
  (`root=PARTUUID=997df87d-02`). No A/B layout.
- USB gadget serial is set up in `cmdline.txt`: `modules-load=dwc2,g_serial
  g_serial.iManufacturer=fleetd g_serial.iProduct=pi-01 g_serial.iSerialNumber=pi01`, `dtoverlay=dwc2`
  in config.txt; `serial-getty@ttyGS0` enabled (login console on the gadget port).
- The Pi is powered through its USB **data** port from the MEGA4, so a hub power-cycle is a real
  power cut.
- Imaging note: the Ubuntu apt `rpi-imager` is too old for Trixie OS customisation (user, Wi-Fi, SSH
  key); use the current release from raspberrypi.com.

## Udev (agent host)

`deploy/udev/52-uhubctl.rules`; install instructions in the file and in docs/build-log.md (Phase 4.3).
With it, uhubctl works as a `dialout` user. On this host uhubctl currently falls back to libusb port
control (the sysfs `disable` files were not covered by the first installed version of the rule).
Consequence, measured: **the kernel only sees the disconnect when power comes back**, so the by-id
link stays (stale) during the off period. The drivers wait for it to vanish before waiting for it to
reappear. Power is really cut: an ESP32 frozen with `HANG` answers PONG after a cycle.

## Measured timings

### ESP32-S3 (all three boards)

| What | Runs | Measured | Timeout used |
|---|---|---|---|
| Open port resets the board? | 3 | no (DTR/RTS opened de-asserted) | — |
| Probe (open + `\nPING\n` -> PONG) | 9 | 38–82 ms | PONG 2 s (spec); probe step 3 s |
| RTS reset -> `READY` | 15 | 142–146 ms (243 ms through `Reboot`) | 3 s |
| esptool write-flash of the 4 MB merged golden image | 9 | 26.9–27.2 s | 90 s |
| Flash done -> PONG | 9 | 82–92 ms | (covered by probe) |
| uhubctl `cycle -d 2` | 9 | 2.04 s | — |
| By-id path present -> PONG after power-on | 9 | 468–705 ms | 3 s |
| `PowerCycle` total (driver) | 3 | 2.60–2.73 s | 15 s |

Raw boot output after an RTS reset (note the glitch byte before READY):
`ESP-ROM:esp32s3-20210327 ... entry 0x403c889c\r\n\x80READY\r\n`.

### Raspberry Pi Zero W

| What | Runs | Measured | Timeout used |
|---|---|---|---|
| SSH probe (`ssh pi-01 true`) | 5 | 1.0–1.9 s; first one 5.5 s (mDNS lookup) | 15 s |
| `sudo reboot` -> SSH down | 3 | 24.7–25.1 s | — |
| `sudo reboot` -> gadget serial back | 3 | 55.5–56.2 s | — |
| `sudo reboot` -> SSH up | 3 | 188.2–192.1 s | 300 s |
| `sudo poweroff` -> gadget gone | 2 | 23.9–25.9 s | 60 s |
| power on -> gadget serial back | 1 | 34.8 s | — |
| power on -> SSH up | 1 | 170.4 s | 300 s |

The kernel is up (gadget back) within about 35–56 s; the remaining ~2 minutes until SSH answers are
Wi-Fi joining the phone hotspot plus mDNS. This dominates every Pi timeout. Driver step timeouts:
probe 15 s, reboot 390 s (60 s down + 300 s up + 30 s), power-cycle 393 s. The worst-case Pi ladder
(probe + reboot + probe + power-cycle + probe) is about 14 min, more than the old 10 min command
timeout, so the hardware agent config uses `command_timeout: 20m` and fleetd `--recovery-timeout 21m`.

Driver-level hardware runs: Pi `Reboot` 2 min 54 s, `PowerCycle` (clean poweroff + cut + boot)
3 min 16 s.
