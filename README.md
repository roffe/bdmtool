# BDMTool

![BDMTool main window](screenshot.png)

Reads and writes SAAB Trionic (and Volvo CEM) ECU flash and SRAM over BDM
(Background Debug Mode). A extended Go/Fyne version of Jānis Silins' BDM Tool.

## Supported adapters

- CombiAdapter (incl. MkII and STM32 clones). The firmware version is read
  at connect. From CombiAdapter firmware 2.0, Identify ECU works, and erase
  and write run the same CPU32 flash drivers as ardubdm. Both use the
  firmware's block write (`0x4f`) and run until BGND (`0x50`). That covers the T5 28F010 erase and every
  28F010/29F write; an SRAM restore is a block write too. Firmware 1.x, the
  MkII and the clones keep the adapter's own `0x4c`/`0x4d` routines.
- USB BDM
- USB BDM MkII
- ArduBDM (ATmega328P/PB over USB serial). Pick its port in the Port field: the drop down lists every serial port with what is plugged into it, and on Linux fills in the /dev/serial/by-id path.
- bdmtoy (STM32F103, USB `ffff:0107`) on firmware 2.2 or later, old-style CPU32 BDM. See [bdmtoy](#bdmtoy).

## Supported ECUs

- Trionic 5.2
- Trionic 5.5 (28F010 chips)
- Trionic 5.5 (AM29F010 chips)
- Trionic 7
- Trionic 8
- Trionic 8 MCP (MC68F375 coprocessor, ardubdm only)
- MC68331
- Volvo CEM
- Saab SID (HCS12), ArduBDM only
- Saab SRS 12771237 (HCS12), ArduBDM only
- Saab SIU 12767386 (HCS12), ArduBDM only

### MC68331

The GM CANdi module: MC68331, one Am29F200B (256 KB) at 0 and two K6X1008
SRAMs (256 KB) at 0x100000. The chip-select and clock values come from the
module's own firmware, via bdmtoy's `initCandi()`. The flash is ordinary AMD
29Fxxx, so erase and write use the same routines as a Trionic 7; the CPU32
flash driver runs from the module's external SRAM, because the 68331's
internal TPU RAM would have to be mapped on top of it. Not yet bench-verified.

### Trionic 8 MCP

The MCP's flash, SRAM and DPTRAM are all on the MC68F375 itself and are
unmapped after a reset into BDM, so connecting maps them and takes the PLL to
24 MHz. The image is 256 KB + the 256-byte shadow row, 0x40100 bytes, the
shadow last -- the same layout bdmtoy uses. There is no command interface in
the array: every program and erase pulse is timed by a CPU32 driver uploaded
to DPTRAM (`driver/cmfi` in the ardubdm repo, vendored from bdmtoy, embedded
here as `cpu32cmfi.bin`). That driver is why the MCP works on ardubdm only;
the CombiAdapter and USB BDM program flash in their own firmware and refuse
this ECU. Not yet bench-verified.

### Saab SID (HCS12)

The 9-5 MY04-05 SID's MC9S12DJ256B (part 2761131), not CPU32. Needs an
ArduBDM on firmware 1.5 or later and the HCS12 cable from the ardubdm README
(`h` HCS12): BKGD on header pin 8, RESET 7, VDD 9, GND 3/5, pins 4 and 6
bridged in the plug. Keep it on the SID only: CPU32 commands go out on BKGD
through that cable, so with this ECU type selected Reset, Stop and Identify
send HCS12 commands or nothing. On firmware 1.5 an adapter sitting idle
holds BKGD low and the SID starts halted on its next reset; 1.6 keeps BKGD
released, so the cable can stay on.

- Flash is the 256 KiB paged flash, pages 30-3F, page 30 first in the file
  (the same layout as bdmtoy and the wire dumps). Read takes about 35 s.
- The SRAM buttons read and write the 4 KiB EEPROM (`eeprom.bin`) and are
  called EEPROM while the SID is selected.
- Write first has the SID checksum every KiB of its flash (`hcs12sum.bin`,
  `driver/hcs12sum.s` in the ardubdm repo, under a second) and loads only the
  KiBs whose sums differ from the file, then checks the sums again instead of
  reading everything back. Moving data over BDM is the slow part (about
  7 KB/s), so a small change takes seconds where loading and reading back the
  whole 256 KiB took over a minute. The KiBs that do go across are programmed
  by bdmtoy's HCS12 RAM drivers (`hcs12flash.bin`, `hcs12eeprom.bin`, from
  bdmtoy's `host/core/targets/drivers/hcs12`), which also compare each sector
  and erase and program only the ones that differ. Erase before writing
  is ignored, and Erase on its own is refused: a blank HCS12 flash comes up
  secured on the next reset.
- Write refuses a file whose security byte (FF0F, the last page) has SEC bits
  other than 10. That image would come up secured: BDM shut out until flash and
  EEPROM are mass erased. Stock SIDs have FE there (unsecured, no backdoor
  key) and FF in the protection bytes FF0A-FF0D (nothing protected).
- Every operation resets the SID into special single-chip mode, halted in
  BDM. Its BDM answers no SYNC, so the BDM clock is fixed at 2.097 MHz
  (4.194 MHz crystal, PLL off); the flash and EEPROM clock is 168 kHz.

Bench-tested with the `h` commands by hand on a SID (reads, RAM, EEPROM
program and erase). BDM Tool's read of flash and EEPROM is bench-verified
(2026-12-05: flash 33 s, both match earlier dumps). Writing back the
identical image ran the flash driver over every sector in 39 s and left the
flash unchanged. A write that changed three sectors took 40 s and read back
identical.

### Saab SRS 12771237 (HCS12)

The NG 9-3 airbag module (2006-2009): an MC9S12DT128 family part
(SC101164CPVL, mask 1L59W), 128 KB flash in pages 38-3F and a 2 KB EEPROM.
Same ArduBDM and cable as the SID, wired to pins 23 (BKGD), 42 (RESET),
41 (VDDR) and 40 (VSSR) of the 112-pin LQFP.

- The board resets a CPU that sits halted in BDM about 140 ms after RESET
  goes high: it wants a 1 MHz clock on PP5 and 20 us low pulses on PT4. So
  right after the reset into BDM BDM Tool starts a 47-byte RAM stub at 1000
  that does just that (`srskick.bin`, from the ardubdm repo's
  `driver/srskick.s`) and reads with hardware commands while it runs. Stop
  does the same, so the CPU stays put instead of being reset.
- The board also holds RESET low for 0.7-0.9 s after every reset pulse,
  which needs ArduBDM firmware that waits up to 1.5 s for it.
- The EEPROM buttons and `read-sram` read the board's 95320 (4 KB SPI
  EEPROM on SPI1, CS on PP3), where the software keeps its data; the HCS12's
  own 2 KB EEPROM is blank and never switched on. A 168-byte RAM program
  (`srs95320.bin`, from the ardubdm repo's `driver/srs95320.s`) reads it the
  way the firmware does and keeps the watchdog fed while it does, with a PT4
  pulse every 1000 us off the timer like the firmware's 1 ms tick. Pulses
  spaced by a byte count got it reset.
- The EEPROM write buttons and `write-sram` write a 4 KB image to the
  95320: a 233-byte RAM program (`srs95320w.bin`, `driver/srs95320w.s`)
  feeds the watchdog while the image is loaded into RAM, then programs it
  like the firmware does (WREN, `02` + address + a 32-byte page, RDSR
  until the write cycle ends). BDM Tool then reads it back and compares.
- The software updates the 95320 while it runs (counters), so two dumps
  taken with the module running in between differ in a few bytes.
- Flash Write works like the SID's (checksums first, only the KiBs that
  differ, checksums again after) but through one RAM program that never
  halts (`srsflash.bin`, `driver/srsflash.s`): it feeds the watchdog,
  checksums the flash and erases and programs a KiB on commands written
  over BDM while it runs. It erases both 512-byte halves of a KiB, so it
  doesn't matter whether the part's sectors are 512 or 1024 bytes. Erase on
  its own is refused, as on the SID.

Bench-verified 2026-12-07: flash in 32 s, identical to a separate dump made
with the stub by hand; the 95320 in 2 s, two reads identical; a 95320 write
in 4.7 s with verify, after which the module's software loaded its
configuration from it instead of its defaults; Stop leaves the stub running.
2026-12-08: writing back the identical flash image took 1.5 s (checksums
only); a write that changed one KiB (page 3D, B000) took 2.4 s, writing the
original back another 2.4 s, and a read afterwards matched the original dump.

### Saab SIU 12767386 (HCS12)

The MY06+ 9-5 SIU, the SID's successor without a display, which snaps onto
the back of the MIU: an MC9S12DG128 (mask 3L40K, DT128 family), 128 KB
flash in pages 38-3F and a 2 KB EEPROM. Same ArduBDM and cable as the SID,
wired like the SID too, since it has the same 80-pin QFP: pins 15 (BKGD),
30 (RESET), 29 (VDDR) and 28 (VSSR).

- Its BDM answers SYNC (2.09 MHz, a 4.19 MHz crystal like the SID's). The
  board leaves a CPU halted in BDM alone, so no keepalive stub is needed.
- Out of reset the DG128's 8 KB RAM covers 0000-1FFF, which is not where
  the SID's drivers run (2000-3FFF) and hides an EEPROM mapped below 2000.
  So after the reset into BDM, BDM Tool writes INITRM 39 (RAM at 2000-3FFF,
  where the SIU's own software keeps it) before mapping the EEPROM at 4000.
- Read, write, EEPROM and the checksum compare work like the SID's. The
  KiBs that differ are programmed by `hcs12kib.bin` (`driver/hcs12kib.s`
  in the ardubdm repo) instead of bdmtoy's flash driver: same parameters,
  but it erases both 512-byte halves of a KiB before programming, so it
  doesn't depend on the part's sector size. The EEPROM goes through
  bdmtoy's EEPROM driver.

Bench-verified 2026-12-10 on a 12767386: flash read in 16.6 s and the
EEPROM in 0.3 s, both identical to earlier dumps made with the `h` commands.
Writing back the identical flash found 0 of 128 KiB differing (0.5 s), and
the identical EEPROM took 0.4 s. A test image with one byte changed in the
empty page 3C wrote in 1.1 s and verified, and so did writing the original
back. The SIU ran normally afterwards.

## Build and run

Requires Go and libusb-1.0 development headers (CombiAdapter, USB BDM and bdmtoy use libusb). On Linux the Fyne/GLFW build also needs the X11 and Wayland development headers (`xorg-dev libwayland-dev libxkbcommon-dev` on Debian/Ubuntu); build with `-tags=x11` or `-tags=wayland` to compile only one backend.

```sh
go build -o bdmtool .
./bdmtool
```

To regenerate the screenshot above (renders offscreen, no display needed):

```sh
./bdmtool -screenshot screenshot.png
```

## Command line

With operations after the flags it runs them without opening the window, in order on one
connection, with progress on stderr:

```fish
bdmtool -port /dev/ttyACM0 -ecu sid write sid.bin reset
bdmtool -adapter CombiAdapter -ecu "trionic 7" read t7.bin
bdmtool -h                   # flags and the operations
```

`-port` alone means an ArduBDM; the other adapters are picked with `-adapter`. `-ecu` takes the
type from the window's list, without case, or any part of one name that matches only it.
Operations: `read`, `write`, `verify` (each with a file), `erase`, `read-sram`, `write-sram`
(the EEPROM on the SID), `info`, `stop`, `reset`. A write does not verify by itself except on the
HCS12 ECUs; add `verify FILE` after it. The Windows release is a windowed app and prints nothing there.

## Embedding

The tool is package `github.com/roffe/bdmtool/v3/bdm`, a Fyne widget; `main.go`
is just the standalone window around it. To host it in another Fyne app:

```go
ui := bdm.New(&bdm.Config{
	Window:   win,                                       // dialogs open over it
	OpenFile: func(ext string, fn func(path string)) {}, // host's native pickers
	SaveFile: func(name, ext string, fn func(path string)) {},
	OnExit:   func() { /* close the panel */ },
})
// place ui anywhere a fyne.CanvasObject goes; call ui.Disconnect() when it closes.
```

The firmware upload entries are only in `ui.Menu()`. One instance per process.

## bdmtoy

BDM Tool needs bdmtoy **firmware 2.2 or later**, and refuses older firmware
at connect. Compared with the upstream firmware it fixes old-BDM reads of
slow memory, address 0, BDM reset and halt, and a USB hang; adds a USB
bootloader; keeps BKPT pulled up while idle, so an ECU powered up with the
dongle on it does not come up halted; and is a plain vendor USB device that
Windows installs WinUSB for by itself. It comes from the bdmtoy repository
(`firmware/`, see its `firmware/README.md`).

Coming from the upstream firmware, flash `bin/bdmtoy-full.hex` (bootloader and
app) over SWD once: ST-LINK with `make flash`, or STM32CubeProgrammer,
BOOT0 = 0. After that, Firmware → bdmtoy updates it over USB (see
[Adapter firmware](#adapter-firmware)).

bdmtoy is driven over libusb, as its own host does. On Linux it needs a udev
rule for access:

    ACTION=="add", SUBSYSTEM=="usb", ATTR{idVendor}=="ffff", ATTR{idProduct}=="0107", GROUP="uucp", MODE="0660", TAG+="uaccess"

and one more for its bootloader, which firmware updates go through:

    ACTION=="add", SUBSYSTEM=="usb", ATTR{idVendor}=="ffff", ATTR{idProduct}=="0108", GROUP="uucp", MODE="0660", TAG+="uaccess"

On Windows the dongle and its bootloader both get the WinUSB driver by
themselves (Microsoft OS 2.0 descriptors), so there is no Zadig step.

Bench-tested on a Trionic 7: Identify and Info, read flash (512 KB in 2.1 s),
erase and write (11 s), and SRAM read and write. The BDM clock is 1 MHz out
of reset and for the prep table, then 6 MHz once the prep has set the CPU
clock to 16 MHz or more (T5, T7, MC68331); otherwise (T8) it stays at 1 MHz.
Trionic 5 and 8 are untested on it; the MCP is ardubdm only.

- Stop halts a running ECU through BKPT without resetting it, so Info shows
  the ECU's own setup. Every flash operation still resets into BDM first, so
  the prep table gets the write-once registers.
- SRAM is reached after that reset, through the prep's chip selects. Only the
  Trionic 7 is set up for it: its SRAM also needs the power latch at
  `0xFFF706`, which its own code would set.

`BDMTOY_HW=1 BDMTOY_REF=$PWD/flash.bin go test ./bdm -run HardwareToy -v`
runs Info, Identify, a flash dump compared against the reference, and an SRAM
read against a connected bdmtoy. `BDMTOY_WRITE=$PWD/image.bin` also erases
and writes that image first. `BDMTOY_UPDATE=1 go test ./bdm -run HardwareToyUpdate -v`
updates the dongle with the built-in firmware.

## Credits

- Go/Fyne port by Joakim "Roffe" Karlsson.
- Original BDM Tool v2.13 by Jānis Silins, 2009-2016.
- Portions of code from BDM v0.90, Scott Howard, 1992.
- Flash routines transcribed from Just4Trionic (Sophie Dexter).
- Trionic 8 MCP setup and its CMFI flash driver from bdmtoy.

For non-commercial use only.

If you like the software please [donate](https://paypal.me/roffe84) 💕


## Adapter firmware

The Firmware menu flashes the firmware images built into BDM Tool.

- **ArduBDM → 1.7 (latest)** writes the ardubdm firmware to the board on the selected
  serial port.
- **CombiAdapter → 1.1 (legacy)** / **2.6 (latest)** writes CombiAdapter
  firmware over the adapter's USB bootloader. It takes 10 to 15 seconds and
  the adapter restarts when it is done. On Windows, 2.1 and later need no Zadig:
  Windows installs WinUSB for them on their own. 2.2 gives each adapter its own
  USB serial number, so Windows can tell several apart. 2.3 runs on the V1
  board (2010, LPC1764) too; 2.0–2.2 crash on it. 2.6 clears the CAN ID filter when CAN closes, so after switching ECU the adapter no longer passes only the old one's IDs. Firmware 2.0 and later reboot into
  the bootloader on request. Older firmware can't, so the upload asks you to
  unplug the adapter and plug it back in, waits up to 30 seconds for that, and
  catches the bootloader in the 4 seconds it runs after power-up. The bootloader itself is never
  overwritten, so a failed upload can always be repeated. Only the original
  LPC17xx CombiAdapter is supported; STM32 clones are refused.
- **CombiAdapter → Bootloader 2.1 + 2.6 (latest)** replaces the adapter's
  bootloader with bootloader 2.1, then writes 2.6 through it. One image for
  V1 and V2 boards; the installer refuses a bootloader that doesn't fit a V1
  and leaves the old one in place (2.0 was V2 only). Bootloader 2.1
  flashes firmware in about a second, and hands USB over to the firmware
  without the adapter dropping off the bus. It first uploads bootloader 2.1's
  installer as the firmware, the same way as above. The installer then writes
  the new bootloader, erases itself and restarts the adapter, and bootloader 2.1
  waits, with no time limit, for the firmware that follows. Keep the adapter
  plugged in: if it loses power during the half second the bootloader is
  written, it can only be recovered over SWD or the LPC17xx ROM ISP. If the
  flow stops after the install, the adapter stays in bootloader 2.1 and
  **2.6 (latest)** finishes the job. Running it again on bootloader 2.1 only
  rewrites the firmware.
- **CombiAdapter → Bootloader 1.0 (original) + 2.6** goes back: the same
  flow with an installer carrying the adapter's original 1.0 bootloader, then
  2.6 through it in 4-byte lines (about 7 seconds). **Bootloader 1.0
  (original) + 1.1 (legacy)** does the same with 1.1, restoring a stock
  adapter. The same power warning
  applies. The 1.0 bootloader and 1.x firmware enumerate with serial `BEEF`
  and no WinUSB descriptors, like a stock adapter, so Windows shows them as a
  COM port or as a device with no driver. On a COM port BDM Tool flashes
  through it. With no driver, give the CombiAdapter (`FFFF 0005`) WinUSB with
  Zadig (Options → List All Devices); the adapter waits in the bootloader
  meanwhile, and **1.1 (legacy)** or **2.6 (latest)** finishes the job. Using
  1.x for BDM or CAN on Windows needs that driver anyway.
- **bdmtoy → 2.2 (latest)** writes bdmtoy firmware over its USB bootloader (firmware
  2.0 or later, see [bdmtoy](#bdmtoy)) in about 7 seconds, then reports the
  version it restarted with. An update that is cut off leaves the dongle in
  its bootloader, so it can be repeated. If the dongle does not show up at
  all, set its BOOT1 jumper to 1 and plug it in to keep it in the bootloader.
- **Ctrl+D** opens the CombiAdapter flash dump: it saves the adapter's own
  LPC17xx flash, by default the bootloader (`0x0`, `0x4000`; whole flash is
  `0x20000` on a V1, `0x40000` on a V2). Needs CombiAdapter firmware 2.4+
  (or 1.4); progress and errors show in the main window.

## Identify ECU

With an ardubdm, a bdmtoy, or a CombiAdapter on firmware 2.0 or later,
connected, the "Identify ECU" button first halts the running
ECU and decodes its 68332 SIM registers into the log: CPU clock from SYNCR
(16.78 MHz on a prepped T7), the reason for the last reset (RSR: power-on,
external, watchdog, halt after a double bus fault, loss of clock), watchdog
and bus monitor settings (SYPCR), and the chip-select memory map (base, size,
read/write, byte lanes, wait states). If the ECU cannot be halted it resets
into BDM and reports the reset defaults, saying so.

It then resets into BDM and reads the flash chip IDs the way Just4Trionic
does (a 68377 CPU is reported as Trionic 8 before any flash probe): 29F400 =
Trionic 7, a pair of 28F010 or 29F010 = Trionic 5.5, a pair of 28F512 =
Trionic 5.2 (AMD, Intel and Catalyst 28F parts). A T5.2 fitted with 28F010
chips identifies as Trionic 5.5 (28F010 chips), since that is the flash it
has. Write flash repeats a file smaller than the flash to
fill it, as bdmtoy does, so a 128 KB T5.2 bin goes onto those chips twice:
the CPU boots from one half and runs the code from the other. With either
adapter, writing any Trionic 5 type first reads the chip IDs and switches to the type
the chips match, as bdmtoy sizes its writes from the chips: picking Trionic
5.2 by hand on such a box would write only the upper half and leave the one
it boots from blank. The matching ECU type is selected and the chips are logged, and
the ECU is then reset and left running its own code (with BDM enabled), so a
second Identify shows its real configuration rather than the probe's.

`ARDUBDM_PORT=/dev/ttyACM1 go test -run Hardware -v` runs the same against a
connected adapter from the command line.

## Pogo pin probe

Tick "Wait for pogo pin probe" when you hold a probe on the pads by hand. Click
Read, Erase or Write, pick the file and answer the question, then put the probe
on. The flash operation starts by itself, with a beep, once the ECU has gone into BDM and
the first 1 KB of flash has read the same for a second. With an ArduBDM nothing
is sent to the ECU before VDD on pin 9 is over 2.5 V, and the voltage shows in the
status line. The button you clicked is Cancel while it waits.

If the probe slips there is a low beep and it waits for contact again. A read
then continues 64 to 128 KB before where it stopped, an erase or write starts over. A
write is always verified. A long high beep means done, a long low one failed. On
Linux the sounds need `pw-play`, `paplay` or `aplay`.

A write cancelled after a slip leaves the flash incomplete: write it again
before using the ECU. A Trionic 5 write stops if the flash chips don't match the
selected type, since the probe leaves no hand for the question.

SRAM, Identify, Reset and Stop don't wait for the probe.

## Connecting

The ardubdm PCB has a shrouded 2x5 box header with the standard CPU32 BDM pinout 

    | BDM pin | Signal      | Arduino |
    |---------|-------------|---------|
    | 1       | DS          | D8      |
    | 2       | BERR        | D6      |
    | 3       | GND         | GND     |
    | 4       | BKPT/DSCLK  | D5      |
    | 5       | GND         | GND     |
    | 6       | FREEZE      | D4      |
    | 7       | RESET       | D7      |
    | 8       | IFETCH/DSI  | D3      |
    | 9       | VDD         | A0      |
    | 10      | IPIPE/DSO   | D2      |

The 10-way IDC cable is wired 1:1; the red stripe is pin 1. At the
adapter the plug only fits one way.

`3d/index.html` is an interactive 3D view of the plug on the T5 and T7
headers; open it in a browser (it loads three.js from a CDN).

The ECUs come without the header, so solder one in first.

The T7 board has the same standard 2x5 holes, all ten connected (BERR on pin 2
is wired to the MCU), so the plug goes on pin for pin. A 2x4 header on pins 3 to 10
is enough: leave holes 1 and 2, at the left end by the printed 1, empty.

The T5 has no holes for pins 1 and 2, so there one column of plug holes stays empty: **holes 1 and 2, the
column at the red stripe**, and holes 3-10 go on the pins. Numbers below are
the plug's holes, in parentheses = empty, hanging next to the header.

Hold the ECU with the BDM header side towards you and the big connector at the
far edge. The header is at the near edge: just below the CPU (the large square
chip) on the T5, and to the left of it, next to the flash, on the T7.

```
   +----------------------------------------------------+
   |############### connector (far edge) ###############|
   |                                                    |
   |  Trionic 5         +-----------+                   |
   |                    |   68332   |                   |
   |                    |    CPU    |                   |
   |                    +-----------+                   |
   |                      o o o o                       |
   |                      o o o o  <- BDM               |
   +----------------------------------------------------+
                   near edge, towards you

   +----------------------------------------------------+
   |############### connector (far edge) ###############|
   |                                                    |
   |  Trionic 7                 +-----------+           |
   |                            |   68332   |           |
   |   +---------+              |    CPU    |           |
   |   |  flash  |              |           |           |
   |   +---------+  o o o o o   |           |           |
   |         BDM -> o o o o o   +-----------+           |
   +----------------------------------------------------+
                   near edge, towards you
```

### Trionic 5

Ribbon leaves **upwards**. Empty holes 1 and 2 on the **right**. Same plug,
turned half a turn compared with the T7:

![trionic 5 BDM header](t5.jpg)

```
      ribbon up
        |||||
        |||||
     9  7  5  3  (1)    <- odd row, red stripe at hole 1
    10  8  6  4  (2)    <- even row
    ^^^^^^^^^^^   ^
  on the 2x4 header  empty
```

### Trionic 7

Ribbon leaves **downwards**. All ten holes on the pins, red stripe on the
**left**:

![trionic 7 BDM header](t7.jpg)

```
    2  4  6  8  10      <- even row
    1  3  5  7   9      <- odd row, red stripe at hole 1
    ^^^^^^^^^^^^^^
        |||||
        |||||
     ribbon down
```

### Trionic 8

```
10 9
 8 7
 6 5
 4 3
 2 1
```

### Trionic 8 MCP

```
 2 4 6 8 10
 1 3 5 7 9
```