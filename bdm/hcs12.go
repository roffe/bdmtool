package bdm

// HCS12 (MC9S12) targets on an ArduBDM with firmware 1.5 or later and the
// HCS12 cable (ardubdm README, "h HCS12"). Flash and EEPROM are written by
// bdmtoy's RAM drivers (host/core/targets/drivers/hcs12, flash.s and
// eeprom.s), which erase and program only the sectors that differ.

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	grpHCS12 = 'h'

	hcPPAGE  = 0x0030
	hcINITRM = 0x0010
	hcINITEE = 0x0012
	hcFCLK   = 0x0100 // FCLKDIV, FSTAT at +5
	hcECLK   = 0x0110 // ECLKDIV, ESTAT at +5
	hcBDMACT = 0x40   // BDMSTS (FF01)

	// The SID's 4.194 MHz crystal gives a 2.097 MHz BDM clock out of reset,
	// a SYNC length of 16 MHz * 128 / 2.097 MHz. Its BDM answers no SYNC, so
	// the firmware needs it given; a target that does answer SYNC ignores it.
	// ponytail: 2.1 MHz, PLL + CLKSW would make reads 4x faster once bench-tested
	hcTiming = 0x03D1
	// Flash and EEPROM clock 4.194 MHz / (24+1) = 168 kHz, inside 150-200 kHz.
	hcClkDiv = 0x18

	hcPage   = 0x4000
	hcWindow = 0x8000

	// Driver, stack and buffer in the 12 KiB RAM at 1000-3FFF. The drivers
	// take their parameters above SP: +4 buffer, +6 target address, +8
	// length, +10 page (flash only), and leave 1 in D when done.
	hcDrv = 0x2000
	hcSP  = 0x2FF0
	hcBuf = 0x3000

	// The checksum routine (driver/hcs12sum.s in the ardubdm repo) and its output, 4 bytes per KiB.
	hcSumDrv = 0x2400
	hcSumOut = 0x3400
	hcSumRun = 5 * time.Second // 256 KiB at the 2.1 MHz bus takes about 0.7 s

	hcFlashRun  = 5 * time.Second  // 1 KiB: two 512-byte sector erases and 512 words
	hcEEPROMRun = 20 * time.Second // 1 KiB: up to 256 four-byte sector erases at ~25 ms
)

//go:embed hcs12flash.bin
var hcFlashDriver []byte

//go:embed hcs12eeprom.bin
var hcEEPROMDriver []byte

//go:embed hcs12sum.bin
var hcSumDriver []byte

// hcs12kib (ardubdm driver/hcs12kib.s) takes the same parameters as hcs12flash.bin but erases
// both 512-byte halves of a KiB before programming it, for parts whose sector size isn't known.
//
//go:embed hcs12kib.bin
var hcKibDriver []byte

const siuName = "Saab SIU 12767386 (HCS12)"

// Out of reset the DG128's 8 KiB RAM covers 0000-1FFF, under the SID's driver layout at
// 2000-3FFF and over an EEPROM mapped below 2000. INITRM 39 moves it to 2000-3FFF, where the
// SIU's own software keeps it.
var hcInitRM = map[string]byte{siuName: 0x39}

var hcFlashDrivers = map[string][]byte{siuName: hcKibDriver}

// The SRS board resets a CPU that stops feeding it (PP5 clock, PT4 pulses) about 140 ms
// after RESET goes high, so instead of sitting halted the target runs this from RAM
// (ardubdm driver/srskick.s) and is read with hardware commands.
//
//go:embed srskick.bin
var srsKick []byte

// The SRS keeps its data in a 95320 on SPI1, not in the HCS12's EEPROM (blank, never
// switched on). This reader (ardubdm driver/srs95320.s) copies all 4 KiB to RAM the way
// the firmware reads it, writes 5A to its done flag and goes on feeding the watchdog.
//
//go:embed srs95320.bin
var srs95320 []byte

// srs95320w (ardubdm driver/srs95320w.s) feeds the watchdog until the image is in RAM and
// srsGo is A5, then writes it page by page like the firmware, srsSR = status register before.
//
//go:embed srs95320w.bin
var srs95320w []byte

// srsflash (ardubdm driver/srsflash.s) feeds the watchdog and runs the command written to
// srsGo: srsSumsCmd puts the flash checksums at srsSums, srsProgCmd erases the KiB at srsAddr
// in page srsPage and programs it from srsBuf.
//
//go:embed srsflash.bin
var srsFlash []byte

const (
	srsName    = "Saab SRS 12771237 (HCS12)"
	hcStubAddr = 0x1000

	srsReader = 0x1800
	srsBuf    = 0x0400
	srsSums   = 0x0800
	srsDone   = 0x1400
	srsSR     = 0x1401
	srsGo     = 0x1402
	srsPage   = 0x1403
	srsAddr   = 0x1404

	srsSumsCmd = 1
	srsProgCmd = 2
)

var hcKeepalive = map[string][]byte{srsName: srsKick}

func (e *ECU) hcs12() bool { return e.FlashType == "hcs12" }

// hcFirstPage is the PPAGE of the image's first 16 KiB: flash ends at page 3F.
func hcFirstPage(e *ECU) byte { return byte(0x40 - (e.FlashAddr+e.FlashSize)/hcPage) }

func hcW8(addr uint16, v byte) req {
	return req{frame(grpHCS12, 'B', fmt.Sprintf("%04X%02X", addr, v)), 0}
}
func hcW16(addr, v uint16) req {
	return req{frame(grpHCS12, 'W', fmt.Sprintf("%04X%04X", addr, v)), 0}
}

// hcReg writes CPU register n: 3 PC, 4 D, 5 X, 6 Y, 7 SP.
func hcReg(n byte, v uint16) req {
	return req{frame(grpHCS12, 'A', fmt.Sprintf("%X%04X", n, v)), 0}
}

func (a *ArduBDM) hcRead(code byte, addr uint16, n int) (uint16, error) {
	r, err := a.cmd(grpHCS12, code, fmt.Sprintf("%04X", addr), n)
	return unhex16(r), err
}

// hcInit checks the firmware has the h commands and gives it the SID's timing.
func (a *ArduBDM) hcInit() error {
	major, minor, err := a.Version()
	if err != nil {
		return err
	}
	if uint16(major)<<8|uint16(minor) < 0x0105 {
		return fmt.Errorf("HCS12 needs ArduBDM firmware 1.5 or later, this one is %d.%d: update it from the Firmware menu", major, minor)
	}
	_, err = a.cmd(grpHCS12, 'f', fmt.Sprintf("%04X", hcTiming), 0)
	return err
}

// hcEnter resets the target into special single-chip mode, halted in BDM or running
// its keepalive stub, with its RAM where the drivers run and the EEPROM mapped at
// e.SRAMAddr (above flash in priority).
func (a *ArduBDM) hcEnter(e *ECU) error {
	if err := a.hcHalt(); err != nil {
		return err
	}
	if stub := hcKeepalive[e.Name]; stub != nil {
		if err := a.hcRun(stub, hcStubAddr); err != nil {
			return err
		}
	}
	var reqs []req
	if rm, ok := hcInitRM[e.Name]; ok {
		reqs = append(reqs, hcW8(hcINITRM, rm))
	}
	_, err := a.batch(append(reqs, hcW8(hcINITEE, byte(e.SRAMAddr>>8)|1)))
	return err
}

// hcHalt resets the target into special single-chip mode, halted in BDM.
func (a *ArduBDM) hcHalt() error {
	if err := a.hcInit(); err != nil {
		return err
	}
	if _, err := a.cmd(grpHCS12, 's', "", 4); err != nil {
		return fmt.Errorf("target will not enter BDM: %w", err)
	}
	return nil
}

// hcRun loads prog at addr and starts it on a halted target, then checks the board
// has not reset the CPU: a program that keeps the watchdog fed leaves BDMSTS at 80
// (enabled, not active), a board reset reads as FF.
func (a *ArduBDM) hcRun(prog []byte, addr uint16) error {
	if err := a.hcLoad(addr, prog); err != nil {
		return err
	}
	if _, err := a.batch([]req{hcReg(3, addr), {frame(grpHCS12, 'g', ""), 0}}); err != nil {
		return err
	}
	if s, err := a.hcRead('x', 0xFF01, 2); err != nil {
		return err
	} else if s != 0x80 {
		return fmt.Errorf("RAM program at %04X not running, BDMSTS %02X: the board reset the CPU", addr, s)
	}
	return nil
}

// srsRead95320 reads the SRS's SPI EEPROM through srs95320.bin; the target is left running it.
func (a *ArduBDM) srsRead95320(e *ECU, w io.Writer, prog progressFn) error {
	if err := a.hcHalt(); err != nil {
		return err
	}
	if err := a.hcRun(srs95320, srsReader); err != nil {
		return err
	}
	if err := a.srsWaitDone(time.Second); err != nil { // ~240 ms on the bench
		return fmt.Errorf("95320 reader: %w", err)
	}
	data, err := a.hcBlock(srsBuf, e.SRAMSize)
	if err != nil {
		return err
	}
	if s, err := a.hcRead('x', 0xFF01, 2); err != nil {
		return err
	} else if s != 0x80 {
		return fmt.Errorf("the board reset the CPU during the read, BDMSTS %02X", s)
	}
	prog(e.SRAMSize)
	_, err = w.Write(data)
	return err
}

func (a *ArduBDM) hcReset() error {
	if err := a.hcInit(); err != nil {
		return err
	}
	_, err := a.cmd(grpHCS12, 'R', "", 0)
	return err
}

// hcStop halts the target, or on a board that resets a halted CPU, resets it into its keepalive stub.
func (a *ArduBDM) hcStop(e *ECU) error {
	if hcKeepalive[e.Name] != nil {
		return a.hcEnter(e)
	}
	if err := a.hcInit(); err != nil {
		return err
	}
	_, err := a.cmd(grpHCS12, 'S', "", 0)
	return err
}

func (a *ArduBDM) hcBlock(addr uint16, n uint32) ([]byte, error) {
	return a.rawBlock(frame(grpHCS12, 'D', fmt.Sprintf("%04X%04X", addr, n)), n)
}

func (a *ArduBDM) hcLoad(addr uint16, data []byte) error {
	return a.loadWith(uint32(addr), data, func(uint32) {}, func(addr uint32, n int) []byte {
		return frame(grpHCS12, 'L', fmt.Sprintf("%04X%04X", addr, n))
	})
}

// hcReadFlash reads the paged flash through the 8000-BFFF window, lowest page first,
// from offset e.FlashAddr (the start of a page) to its end.
func (a *ArduBDM) hcReadFlash(e *ECU, w io.Writer, prog progressFn) error {
	if err := a.hcEnter(e); err != nil {
		return err
	}
	for off := e.FlashAddr; off < e.FlashAddr+e.FlashSize; off += arduBlock {
		if off%hcPage == 0 {
			if _, err := a.batch([]req{hcW8(hcPPAGE, hcFirstPage(e)+byte(off/hcPage))}); err != nil {
				return err
			}
		}
		data, err := a.hcBlock(uint16(hcWindow+off%hcPage), arduBlock)
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		prog(off - e.FlashAddr + arduBlock)
	}
	return nil
}

func (a *ArduBDM) srsWaitDone(limit time.Duration) error {
	for end := time.Now().Add(limit); ; time.Sleep(10 * time.Millisecond) {
		v, err := a.hcRead('b', srsDone, 2)
		if err != nil {
			return err
		}
		if v == 0x5A {
			return nil
		}
		if v != 0 {
			return fmt.Errorf("stopped with flag %02X", v)
		}
		if time.Now().After(end) {
			return fmt.Errorf("did not finish (flag %02X)", v)
		}
	}
}

// srsWrite95320 writes a 4 KiB image to the SRS's SPI EEPROM through srs95320w.bin, then
// reads it back with srs95320.bin and compares.
func (a *ArduBDM) srsWrite95320(e *ECU, img []byte, prog progressFn) error {
	if uint32(len(img)) != e.SRAMSize {
		return fmt.Errorf("file is %d bytes, the %s 95320 is %d", len(img), e.Name, e.SRAMSize)
	}
	if err := a.hcHalt(); err != nil {
		return err
	}
	if err := a.hcRun(srs95320w, srsReader); err != nil {
		return err
	}
	err := a.loadWith(srsBuf, img, prog, func(addr uint32, n int) []byte {
		return frame(grpHCS12, 'L', fmt.Sprintf("%04X%04X", addr, n))
	})
	if err != nil {
		return err
	}
	if _, err := a.batch([]req{hcW8(srsGo, 0xA5)}); err != nil {
		return err
	}
	if err := a.srsWaitDone(5 * time.Second); err != nil { // 128 pages, 5 ms write cycle each at most
		return fmt.Errorf("95320 writer: %w", err)
	}
	sr, err := a.hcRead('b', srsSR, 2)
	if err != nil {
		return err
	}
	debugLog("95320 status register before the write: %02X", sr)
	var back bytes.Buffer
	if err := a.srsRead95320(e, &back, func(uint32) {}); err != nil {
		return fmt.Errorf("read back: %w", err)
	}
	for i := range img {
		if back.Bytes()[i] != img[i] {
			return fmt.Errorf("verify failed at %03X: wrote %02X, reads %02X (status register %02X)", i, img[i], back.Bytes()[i], sr)
		}
	}
	return nil
}

func (a *ArduBDM) hcReadEEPROM(e *ECU, w io.Writer, prog progressFn) error {
	if e.Name == srsName {
		return a.srsRead95320(e, w, prog)
	}
	if err := a.hcEnter(e); err != nil {
		return err
	}
	data, err := a.hcBlock(uint16(e.SRAMAddr), e.SRAMSize)
	if err != nil {
		return err
	}
	prog(e.SRAMSize)
	_, err = w.Write(data)
	return err
}

// hcWriteFlash compares checksums of every KiB on the target with the image's and loads and
// programs only the KiBs that differ, then checks the checksums again: moving data over BDM is
// what takes the time (about 7 KB/s at the SID's 2.1 MHz), not the flash.
func (a *ArduBDM) hcWriteFlash(e *ECU, bin []byte, prog progressFn) error {
	if uint32(len(bin)) != e.FlashSize {
		return fmt.Errorf("file is %d bytes, %s flash is %d", len(bin), e.Name, e.FlashSize)
	}
	if sec := bin[len(bin)-0xF1]; sec&3 != 2 {
		return fmt.Errorf("the file's security byte (FF0F) is %02X: the %s would come up secured, BDM shut out until flash and EEPROM are mass erased", sec, e.Name)
	}
	srs := e.Name == srsName
	if srs {
		if err := a.hcHalt(); err != nil {
			return err
		}
		if err := a.hcRun(srsFlash, srsReader); err != nil {
			return err
		}
	} else if err := a.hcEnter(e); err != nil {
		return err
	}
	want := hcSumBlocks(bin)
	have, err := a.hcSums(e)
	if err != nil {
		return err
	}
	var offs []int
	for i := range want {
		if have[i] != want[i] {
			offs = append(offs, i*arduLoad)
		}
	}
	debugLog("%d of %d KiB differ", len(offs), len(want))
	if len(offs) == 0 {
		prog(e.FlashSize)
		return nil
	}
	total := uint64(len(offs) * arduLoad)
	at := func(off int) (uint16, byte) {
		return uint16(hcWindow + off%hcPage), hcFirstPage(e) + byte(off/hcPage)
	}
	p := func(d uint32) { prog(uint32(uint64(d) * uint64(e.FlashSize) / total)) }
	if srs {
		err = a.srsProgram(bin, offs, at, p)
	} else {
		drv := hcFlashDriver
		if d, ok := hcFlashDrivers[e.Name]; ok {
			drv = d
		}
		err = a.hcProgram(drv, hcFCLK, bin, offs, hcFlashRun, at, p)
	}
	if err != nil {
		return err
	}
	if have, err = a.hcSums(e); err != nil {
		return err
	}
	for i := range want {
		if have[i] != want[i] {
			return fmt.Errorf("verify failed: page %02X %04X differs from the file",
				hcFirstPage(e)+byte(i*arduLoad/hcPage), hcWindow+i*arduLoad%hcPage)
		}
	}
	return nil
}

// srsCmd has srsflash.bin run cmd on page and addr and waits for it.
func (a *ArduBDM) srsCmd(cmd, page byte, addr uint16, limit time.Duration) error {
	if _, err := a.batch([]req{hcW8(srsDone, 0), hcW8(srsPage, page), hcW16(srsAddr, addr), hcW8(srsGo, cmd)}); err != nil {
		return err
	}
	return a.srsWaitDone(limit)
}

// srsProgram loads each KiB at offs into srsBuf and has srsflash.bin erase and program it.
// A flag of 10 or 20 is FSTAT's ACCERR or PVIOL: the flash refused the command.
func (a *ArduBDM) srsProgram(data []byte, offs []int, at func(off int) (uint16, byte), prog progressFn) error {
	for i, off := range offs {
		if err := a.hcLoad(srsBuf, data[off:off+arduLoad]); err != nil {
			return err
		}
		addr, page := at(off)
		if err := a.srsCmd(srsProgCmd, page, addr, hcFlashRun); err != nil {
			return fmt.Errorf("flash page %02X %04X: %w", page, addr, err)
		}
		prog(uint32((i + 1) * arduLoad))
	}
	return nil
}

func (a *ArduBDM) hcWriteEEPROM(e *ECU, img []byte, prog progressFn) error {
	if e.Name == srsName {
		return a.srsWrite95320(e, img, prog)
	}
	if uint32(len(img)) != e.SRAMSize {
		return fmt.Errorf("file is %d bytes, %s EEPROM is %d", len(img), e.Name, e.SRAMSize)
	}
	if err := a.hcEnter(e); err != nil {
		return err
	}
	return a.hcProgram(hcEEPROMDriver, hcECLK, img, nil, hcEEPROMRun, func(off int) (uint16, byte) {
		return uint16(e.SRAMAddr) + uint16(off), 0
	}, prog)
}

// hcSums has the target checksum its flash, one s1<<16|s2 per KiB, lowest page first.
// On the SRS srsflash.bin has to be running already.
func (a *ArduBDM) hcSums(e *ECU) ([]uint32, error) {
	n := e.FlashSize / arduLoad
	out := uint16(hcSumOut)
	if e.Name == srsName {
		out = srsSums
		if err := a.srsCmd(srsSumsCmd, hcFirstPage(e), 0, hcSumRun); err != nil {
			return nil, fmt.Errorf("flash checksums: %w", err)
		}
	} else {
		if err := a.hcLoad(hcSumDrv, hcSumDriver); err != nil {
			return nil, err
		}
		if _, err := a.batch([]req{
			hcReg(4, uint16(e.FlashSize/hcPage)<<8|uint16(hcFirstPage(e))), hcReg(6, hcSumOut),
			hcReg(7, hcSP), hcReg(3, hcSumDrv), {frame(grpHCS12, 'g', ""), 0},
		}); err != nil {
			return nil, err
		}
		if err := a.hcWait(hcSumRun); err != nil {
			return nil, fmt.Errorf("flash checksums: %w", err)
		}
	}
	raw, err := a.hcBlock(out, 4*n)
	if err != nil {
		return nil, err
	}
	sums := make([]uint32, n)
	for i := range sums {
		sums[i] = binary.BigEndian.Uint32(raw[4*i:])
	}
	return sums, nil
}

// hcSumBlocks is hcs12sum.s on the host: per KiB, s1 sums the big-endian words, s2 the running s1.
func hcSumBlocks(bin []byte) []uint32 {
	sums := make([]uint32, len(bin)/arduLoad)
	for i := range sums {
		var s1, s2 uint16
		for k := i * arduLoad; k < (i+1)*arduLoad; k += 2 {
			s1 += binary.BigEndian.Uint16(bin[k:])
			s2 += s1
		}
		sums[i] = uint32(s1)<<16 | uint32(s2)
	}
	return sums
}

// hcProgram writes data with one of the RAM drivers, a kilobyte per run, on a target halted in
// BDM: the KiBs at offs, or all of them for nil. at gives each run's target address and page,
// clk is the array's clock divider register.
func (a *ArduBDM) hcProgram(drv []byte, clk uint16, data []byte, offs []int, limit time.Duration,
	at func(off int) (uint16, byte), prog progressFn) error {
	if offs == nil {
		for off := 0; off < len(data); off += arduLoad {
			offs = append(offs, off)
		}
	}
	// A byte write to ECLKDIV is ignored on the SID's MC9S12DJ256B, a word write loads it.
	if _, err := a.batch([]req{hcW16(clk, hcClkDiv<<8), hcW8(clk+5, 0x30)}); err != nil {
		return err
	}
	if v, err := a.hcRead('b', clk, 2); err != nil {
		return err
	} else if v != 0x80|hcClkDiv {
		return fmt.Errorf("clock divider at %04X reads %02X, want %02X", clk, v, 0x80|hcClkDiv)
	}
	if err := a.hcLoad(hcDrv, drv); err != nil {
		return err
	}
	for i, off := range offs {
		addr, page := at(off)
		if err := a.hcLoad(hcBuf, data[off:off+arduLoad]); err != nil {
			return err
		}
		if _, err := a.batch([]req{
			hcW16(hcSP+4, hcBuf), hcW16(hcSP+6, addr), hcW16(hcSP+8, arduLoad), hcW8(hcSP+10, page),
			hcReg(7, hcSP), hcReg(3, hcDrv), {frame(grpHCS12, 'g', ""), 0},
		}); err != nil {
			return err
		}
		if err := a.hcWait(limit); err != nil {
			return fmt.Errorf("driver run at page %02X %04X: %w", page, addr, err)
		}
		prog(uint32((i + 1) * arduLoad))
	}
	return nil
}

// hcWait polls BDMSTS until the driver's BGND, then checks its result in D.
func (a *ArduBDM) hcWait(limit time.Duration) error {
	for end := time.Now().Add(limit); ; time.Sleep(5 * time.Millisecond) {
		s, err := a.hcRead('x', 0xFF01, 2)
		if err != nil {
			return err
		}
		if s&hcBDMACT != 0 {
			break
		}
		if time.Now().After(end) {
			return errors.New("driver did not finish")
		}
	}
	r, err := a.cmd(grpHCS12, 'a', "4", 4)
	if err != nil {
		return err
	}
	if d := unhex16(r); d != 1 {
		return fmt.Errorf("driver returned %04X", d)
	}
	return nil
}
