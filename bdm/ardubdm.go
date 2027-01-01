// Package bdm: ardubdm (ATmega328PB bit-banged CPU32 BDM) transport over a
// serial port, 1 Mbaud 8N1.
//
// Same ASCII line protocol as the USB BDM (usbbdm.go) with two differences:
// text replies carry a CRLF before the flag byte, and there is no flash group.
// Erase and program are therefore driven from here through plain memory
// writes, transcribed from Just4Trionic's bdmtrionic.cpp (Sophie Dexter).
// Commands are pipelined, one window of them in flight ahead of the replies,
// because a USB-serial round trip costs milliseconds; the window keeps the
// firmware's 1 KB receive buffer from overflowing when BDM lags the link.
package bdm

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"go.bug.st/serial"
)

const (
	arduBaud = 1000000
	// ponytail: a Nano auto-resets on DTR when the port opens; optiboot needs
	// ~1.5 s before the sketch answers. Bump if the first connect fails.
	arduConnect = 3 * time.Second
	arduTimeout = 2 * time.Second
	arduBlock   = 4096 // bytes per block dump (mD)
	arduLoad    = 1024 // bytes per block write (mS): the firmware's RX buffer
	arduWindow  = 384  // command bytes in flight; two windows fit that buffer
	arduChunk   = 256  // flash bytes per pipelined batch (28F010 path)

	// CPU32 flash driver (ardubdm/driver/am29prog.s): parameter block offset,
	// its size, and the data per run so params+data fit one block write.
	am29DrvParams = 0x60
	am29DrvHeader = 20
	am29DrvData   = arduLoad - am29DrvHeader
	am29SWSR      = 0xFFFA27 // SIM software watchdog service register

	cmdBlockRead  = 'D'
	cmdBlockWrite = 'S'
	cmdReadWord   = 'w'
	cmdReadByte   = 'b'

	am29EraseTimeout = 200 * time.Second // T8 worst case, per Just4Trionic
	am29EraseTypical = 6 * time.Second   // T7 29F400 chip erase on the bench, for the progress bar

	// CPU32 28F010 driver (ardubdm/driver/am28prog.s): parameter block offset,
	// header size, data per run, and its dbra delay counts. The counts assume
	// the 16.78 MHz the T5 prep sets and ~6 clocks per dbra iteration; the
	// driver's timing mode measures them before any erase.
	am28DrvParams = 0x180
	am28DrvHeader = 24
	am28DrvData   = arduLoad - am28DrvHeader
	am28Delay10us = 28
	am28Delay6us  = 17
	am28Delay10ms = 28000
	am28ModeProg  = 1
	am28ModeErase = 2
	am28ModeTime  = 3

	// CPU32 CMFI driver (ardubdm/driver/cmfi): the on-chip flash of the
	// MC68F375, the Trionic 8 MCP. Commands go in D0, status comes back in D0.
	cmfiArray     = 0x40000 // 8 x 32 KB main array
	cmfiShadow    = 0x100   // 256-byte shadow row, seen at the bottom of the array with SIE set
	cmfiBufOffset = 0x800   // source buffer, past the driver and its stack (driver + 0x7FC)
	cmfiChunk     = 1024    // bytes per driver run: 64-byte aligned, and one block write
	cmfiMCR       = 0xFFF800
	cmfiSIE       = 0x2000 // CMFIMCR shadow information enable
	cmfiOpWrite   = 1
	cmfiOpErase   = 2
	cmfiOpInit    = 4
	cmfiOK        = 1 // driver status for "all went ok"

	cmfiEraseTimeout = 60 * time.Second // one 1 s pulse per sector plus margin reads (the wire format caps at 65 s)
	cmfiWriteTimeout = 30 * time.Second
)

// ArduBDM is an ardubdm adapter on a serial port.
type ArduBDM struct {
	p   io.ReadWriteCloser
	tmo time.Duration
}

// cpu32 is what the CPU32 flash drivers need from an adapter: block
// transfers to and from target RAM, registers, and run until BGND. ardubdm
// and bdmtoy have them, and so does the CombiAdapter from firmware 2.0.
type cpu32 interface {
	load(addr uint32, data []byte, prog progressFn) error
	block(addr, n uint32) ([]byte, error)
	writeMem(addr, val uint32, size int) error
	readMem(addr uint32, size int) (uint32, error)
	writeSysReg(reg byte, v uint32) error
	readReg(n byte) (uint32, error)
	RunWaitFor(addr uint32, limit time.Duration) (uint32, error)
}

// flasher runs the CPU32 flash drivers through an adapter.
type flasher struct {
	cpu32
	// 28F driver delay counts, calibrated by am28Setup against wall time.
	d10us, d6us, d10ms uint16
}

func (a *ArduBDM) drv() *flasher { return &flasher{cpu32: a} }

// OpenArdu connects to an ardubdm on the given port.
func OpenArdu(name string) (*ArduBDM, error) {
	p, err := serial.Open(name, &serial.Mode{
		BaudRate: arduBaud,
		InitialStatusBits: &serial.ModemOutputBits{
			DTR: false,
			RTS: true,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	_ = p.SetReadTimeout(100 * time.Millisecond)
	// DTR must stay asserted past the AVR's 65 ms reset start-up delay. A
	// shorter pulse leaves a board without a clamp diode on RESET (Nanos,
	// the first v3 boards) streaming zeros instead of booting.
	reset := func() {
		_ = p.SetDTR(true)
		time.Sleep(250 * time.Millisecond)
		_ = p.SetDTR(false)
	}
	// After a plug the board can sit silent until reset, and the open alone
	// does not always pulse DTR, so reset it here on every connect.
	reset()
	a := &ArduBDM{p: p}
	err = a.handshake()
	if err != nil && !errors.Is(err, errNoResponse) {
		// A board back-powered from the ECU can keep streaming zeros through
		// the first reset; a second one gets it going.
		reset()
		err = a.handshake()
	}
	if err != nil {
		a.Close()
		return nil, fmt.Errorf("ardubdm on %s did not respond: %w", name, err)
	}
	return a, nil
}

// handshake polls for the firmware instead of sleeping through a possible
// bootloader: a board that did not reset answers at once, one that did
// answers a later try. Boot noise is drained before each attempt.
func (a *ArduBDM) handshake() error {
	a.tmo = 300 * time.Millisecond
	defer func() { a.tmo = arduTimeout }()
	deadline := time.Now().Add(arduConnect)
	for {
		a.drain()
		_, _, err := a.Version()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond) // ponytail: bounds the retry rate if the port errors instead of timing out
	}
}

func (a *ArduBDM) Close() { _ = a.p.Close() }

// =====================
// transport
// =====================

func (a *ArduBDM) write(p []byte) error {
	for len(p) > 0 {
		n, err := a.p.Write(p)
		if err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

var errNoResponse = errors.New("no response from adapter")

// read blocks for exactly n bytes.
func (a *ArduBDM) read(n int) ([]byte, error) {
	buf := make([]byte, n)
	deadline := time.Now().Add(a.tmo)
	for got := 0; got < n; {
		k, err := a.p.Read(buf[got:])
		if err != nil {
			return nil, err
		}
		if k == 0 && time.Now().After(deadline) {
			return nil, errNoResponse
		}
		got += k
	}
	return buf, nil
}

// drain discards input until the adapter has been quiet for a read timeout,
// for at most a second: a board back-powered from the ECU can stream without
// end.
func (a *ArduBDM) drain() {
	buf := make([]byte, 512)
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		n, err := a.p.Read(buf)
		if n == 0 || err != nil {
			return
		}
	}
}

// =====================
// command layer
// =====================

// req is one pipelined command and the number of reply characters it returns.
type req struct {
	cmd []byte
	n   int
}

func wordW(addr uint32, v uint16) req {
	return req{frame(grpMemory, cmdWriteWord, fmt.Sprintf("%s%04X", hex32(addr), v)), 0}
}
func byteW(addr uint32, v byte) req {
	return req{frame(grpMemory, cmdWriteByte, fmt.Sprintf("%s%02X", hex32(addr), v)), 0}
}
func wordR(addr uint32) req { return req{frame(grpMemory, cmdReadWord, hex32(addr)), 4} }

// response reads one reply: the flag byte alone, or n hex characters, CRLF and
// the flag byte. A failed command sends only the error flag.
func (a *ArduBDM) response(n int) ([]byte, error) {
	r, err := a.read(1)
	if err != nil {
		return nil, err
	}
	if r[0] == termErr {
		return nil, errors.New("command failed")
	}
	if r[0] == 'e' { // "err <reason>\r\n" then the error flag
		line := r
		for !bytes.HasSuffix(line, []byte("\r\n")) {
			b, err := a.read(1)
			if err != nil {
				return nil, err
			}
			line = append(line, b...)
		}
		a.read(1)
		return nil, errors.New(string(bytes.TrimSpace(line)))
	}
	if n == 0 {
		if r[0] != termOK {
			return nil, fmt.Errorf("bad reply byte %#02x", r[0])
		}
		return nil, nil
	}
	rest, err := a.read(n + 2)
	if err != nil {
		return nil, err
	}
	r = append(r, rest...)
	if r[n+2] != termOK {
		return nil, fmt.Errorf("bad reply %q", r)
	}
	return r[:n], nil
}

// batch runs the commands pipelined: one window of commands is written
// ahead while the previous window's replies are read, so the firmware never
// holds more than two windows unread.
func (a *ArduBDM) batch(reqs []req) ([][]byte, error) {
	var wins [][]req
	for size, start, i := 0, 0, 0; i <= len(reqs); i++ {
		if i == len(reqs) || size+len(reqs[i].cmd) > arduWindow && i > start {
			wins = append(wins, reqs[start:i])
			start, size = i, 0
		}
		if i < len(reqs) {
			size += len(reqs[i].cmd)
		}
	}
	send := func(w []req) error {
		var buf []byte
		for _, r := range w {
			buf = append(buf, r.cmd...)
		}
		return a.write(buf)
	}
	out := make([][]byte, 0, len(reqs))
	for i := range wins {
		if i == 0 {
			if err := send(wins[0]); err != nil {
				return nil, err
			}
		}
		if i+1 < len(wins) {
			if err := send(wins[i+1]); err != nil {
				return nil, err
			}
		}
		for _, r := range wins[i] {
			v, err := a.response(r.n)
			if err != nil {
				a.drain()
				return nil, fmt.Errorf("%q: %w", bytes.TrimSuffix(r.cmd, []byte{termOK}), err)
			}
			out = append(out, v)
		}
	}
	return out, nil
}

// cmd sends one command and returns its n reply characters.
func (a *ArduBDM) cmd(group, code byte, args string, n int) ([]byte, error) {
	r, err := a.batch([]req{{frame(group, code, args), n}})
	if err != nil {
		return nil, err
	}
	return r[0], nil
}

func unhex16(s []byte) uint16 {
	v, _ := strconv.ParseUint(string(s), 16, 16)
	return uint16(v)
}

// block reads n bytes at addr with one block dump.
func (a *ArduBDM) block(addr, n uint32) ([]byte, error) {
	return a.rawBlock(frame(grpMemory, cmdBlockRead, fmt.Sprintf("%s%04X", hex32(addr), n)), n)
}

// rawBlock sends a block dump command f and reads its n bytes.
func (a *ArduBDM) rawBlock(f []byte, n uint32) ([]byte, error) {
	if err := a.write(f); err != nil {
		return nil, err
	}
	data, err := a.read(int(n) + 1)
	if err != nil {
		return nil, err
	}
	if data[n] != termOK {
		a.drain()
		return nil, errors.New("block read failed")
	}
	return data[:n], nil
}

// debugLog receives adapter diagnostics; the UI points it at its log.
var debugLog = func(string, ...any) {}

// statusLog sets the UI's status line for a phase of a longer operation.
var statusLog = func(string) {}

// dump block-reads size bytes from addr to w.
func (a *ArduBDM) dump(addr, size uint32, w io.Writer, prog progressFn) error {
	for done := uint32(0); done < size; {
		n := min(arduBlock, size-done)
		data, err := a.block(addr+done, n)
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		done += n
		prog(done)
	}
	return nil
}

// load block-writes data to addr.
func (a *ArduBDM) load(addr uint32, data []byte, prog progressFn) error {
	return a.loadWith(addr, data, prog, func(addr uint32, n int) []byte {
		return frame(grpMemory, cmdBlockWrite, fmt.Sprintf("%s%04X", hex32(addr), n))
	})
}

// loadWith block-writes data to addr, framing each block with f.
func (a *ArduBDM) loadWith(addr uint32, data []byte, prog progressFn, f func(addr uint32, n int) []byte) error {
	for done := 0; done < len(data); {
		n := min(arduLoad, len(data)-done)
		if err := a.write(append(f(addr+uint32(done), n), data[done:done+n]...)); err != nil {
			return err
		}
		if _, err := a.response(0); err != nil {
			a.drain()
			return err
		}
		done += n
		prog(uint32(done))
	}
	return nil
}

// =====================
// board / BDM primitives
// =====================

func (a *ArduBDM) Version() (major, minor byte, err error) {
	r, err := a.cmd(grpAdapter, cmdVersion, "", 4)
	if err != nil {
		return 0, 0, err
	}
	return byte(unhex16(r) >> 8), byte(unhex16(r)), nil
}

// VDD is the target's supply voltage at header pin 9.
func (a *ArduBDM) VDD() (float64, error) {
	if err := a.write(frame(grpAdapter, 's', "")); err != nil {
		return 0, err
	}
	var line []byte
	for !bytes.HasSuffix(line, []byte("\r\n\r")) {
		b, err := a.read(1)
		if err != nil {
			return 0, err
		}
		if line = append(line, b...); b[0] == termErr || len(line) > 200 {
			a.drain()
			return 0, errors.New("no pin status from adapter")
		}
	}
	var v float64
	_, err := fmt.Sscanf(string(line), "VDD %fV", &v)
	return v, err
}

// Stop halts the MCU through BKPT. A CPU that already sat in BDM can be out
// of frame sync, and the firmware resyncs only after a failed command, so
// read D0 until a read comes back.
func (a *ArduBDM) Stop() error {
	if _, err := a.cmd(grpMCU, cmdStopMCU, "", 0); err != nil {
		return err
	}
	var err error
	for range 3 {
		if _, err = a.readReg(0); err == nil {
			return nil
		}
	}
	return err
}

func (a *ArduBDM) Restart() error { _, err := a.cmd(grpMCU, 's', "", 0); return err }
func (a *ArduBDM) Reset() error   { _, err := a.cmd(grpMCU, cmdResetMCU, "", 0); return err }

// Run resumes from addr; 0 means the current PC.
func (a *ArduBDM) Run(addr uint32) error {
	_, err := a.cmd(grpMCU, 'r', hex32(addr), 0)
	return err
}

// RunWait runs from addr and waits for the target to drop back into BDM
// (BGND instruction); returns D0.
func (a *ArduBDM) RunWait(addr uint32) (uint32, error) {
	return a.RunWaitFor(addr, 2*time.Second)
}

// RunWaitFor is RunWait with an explicit limit (the adapter's default is 2 s).
func (a *ArduBDM) RunWaitFor(addr uint32, limit time.Duration) (uint32, error) {
	ms := min(limit.Milliseconds(), 0xFFFF)
	tmo := a.tmo
	a.tmo = limit + 2*time.Second
	defer func() { a.tmo = tmo }()
	r, err := a.cmd(grpMCU, 'w', fmt.Sprintf("%s%04X", hex32(addr), ms), 8)
	if err != nil {
		return 0, err
	}
	v, _ := strconv.ParseUint(string(r), 16, 32)
	return uint32(v), nil
}

func (a *ArduBDM) readAReg(n byte) (uint32, error) { return a.readReg(8 + n) }

// readReg reads a data or address register: 0-7 = D0-D7, 8-15 = A0-A7.
func (a *ArduBDM) readReg(n byte) (uint32, error) {
	r, err := a.cmd(grpRegs, 'a', fmt.Sprintf("%02X", n), 8)
	if err != nil {
		return 0, err
	}
	v, _ := strconv.ParseUint(string(r), 16, 32)
	return uint32(v), nil
}

// writeReg writes a data or address register: 0-7 = D0-D7, 8-15 = A0-A7.
func (a *ArduBDM) writeReg(n byte, v uint32) error {
	_, err := a.cmd(grpRegs, 'A', fmt.Sprintf("%02X%s", n, hex32(v)), 0)
	return err
}

func (a *ArduBDM) writeSysReg(reg byte, v uint32) error {
	_, err := a.cmd(grpRegs, cmdWriteSysRegF, fmt.Sprintf("%02X%s", reg, hex32(v)), 0)
	return err
}

func (a *ArduBDM) setFunctionCode(fc uint32) error {
	if err := a.writeSysReg(sysregSFC, fc); err != nil {
		return err
	}
	return a.writeSysReg(sysregDFC, fc)
}

func (a *ArduBDM) writeMem(addr, val uint32, size int) error {
	cmds, err := memCmds(addr, val, size)
	if err != nil {
		return err
	}
	for _, c := range cmds {
		if _, err := a.cmd(grpMemory, c.code, c.args, 0); err != nil {
			return err
		}
	}
	return nil
}

// enterBDM halts the MCU, selects supervisor data space and applies the ECU's
// chip-select / watchdog setup so flash is reachable.
func (a *ArduBDM) enterBDM(e *ECU) error {
	// Reset into BDM (BKPT held low across reset), as Just4Trionic and bdmtoy
	// do: the ECU code never runs, so Prepare below owns the whole setup,
	// including the write-once SYPCR watchdog register. Stop (halt a running
	// ECU) is only the fallback for a board whose BDM does not enable at reset.
	if err := a.Restart(); err != nil {
		if err := a.Stop(); err != nil {
			return fmt.Errorf("target will not enter BDM: %w", err)
		}
	}
	if err := a.setFunctionCode(fcSuperData); err != nil {
		return err
	}
	for _, w := range e.Prepare {
		if w.size == 0 {
			time.Sleep(time.Duration(w.val) * time.Millisecond)
			continue
		}
		if err := a.writeMem(w.addr, w.val, w.size); err != nil {
			return err
		}
	}
	return nil
}

func (a *ArduBDM) enterSRAM(e *ECU) error {
	if e.SRAMSize == 0 {
		return fmt.Errorf("%s has no SRAM defined", e.Name)
	}
	if err := a.Stop(); err != nil {
		return err
	}
	if err := a.setFunctionCode(fcSuperData); err != nil {
		return err
	}
	if err := a.Run(0); err != nil {
		return err
	}
	return a.Stop()
}

// =====================
// flash / SRAM operations
// =====================

func (a *ArduBDM) ReadFlash(e *ECU, w io.Writer, prog progressFn) error {
	if e.hcs12() {
		return a.hcReadFlash(e, w, prog)
	}
	if err := a.enterBDM(e); err != nil {
		return err
	}
	if e.FlashType == "cmfi" {
		return a.readCMFI(e, w, prog)
	}
	return a.dump(e.FlashAddr, e.FlashSize, w, prog)
}

func (a *ArduBDM) ReadSRAM(e *ECU, w io.Writer, prog progressFn) error {
	if e.hcs12() {
		return a.hcReadEEPROM(e, w, prog)
	}
	if err := a.enterSRAM(e); err != nil {
		return err
	}
	return a.dump(e.SRAMAddr, sramBytes(e), w, prog)
}

func (a *ArduBDM) WriteSRAM(e *ECU, snap []byte, prog progressFn) error {
	if e.hcs12() {
		return a.hcWriteEEPROM(e, snap, prog)
	}
	if uint32(len(snap)) != sramBytes(e) {
		return fmt.Errorf("snapshot is %d bytes, %s SRAM is %d", len(snap), e.Name, sramBytes(e))
	}
	if err := a.enterSRAM(e); err != nil {
		return err
	}
	return a.load(e.SRAMAddr, snap, prog)
}

type flashAlgo struct {
	erase   func(*ECU, progressFn) error
	program func(*ECU, []byte, progressFn) error
}

// algo picks the host-side erase/program routines for the ECU's flash chips.
func (a *ArduBDM) algo(e *ECU) (flashAlgo, error) {
	if e.FlashType == "cmfi" {
		return flashAlgo{a.eraseCMFI, a.programCMFI}, nil
	}
	return a.drv().algo(e)
}

// algo picks the erase/program routines that need only the cpu32 primitives.
func (f *flasher) algo(e *ECU) (flashAlgo, error) {
	switch e.FlashType {
	case "29f010", "29f400":
		return flashAlgo{f.eraseAM29, f.programAM29}, nil
	case "28f010":
		return flashAlgo{f.eraseAM28, f.programAM28}, nil
	}
	// ponytail: Volvo CEM's 28F400 needs the Intel block-erase/status flow,
	// which Just4Trionic never had either. Add when someone has one to test.
	return flashAlgo{}, fmt.Errorf("%s flash: erase/write not supported on this adapter", e.FlashType)
}

func (a *ArduBDM) EraseFlash(e *ECU, prog progressFn) error {
	if e.hcs12() {
		return errors.New("HCS12 flash is not erased on its own: Write erases only the sectors it changes, and a blank flash comes up secured")
	}
	f, err := a.algo(e)
	if err != nil {
		return err
	}
	if err := a.enterBDM(e); err != nil {
		return err
	}
	return f.erase(e, prog)
}

func (a *ArduBDM) WriteFlash(e *ECU, bin []byte, erase bool, prog progressFn) error {
	if e.hcs12() {
		return a.hcWriteFlash(e, bin, prog)
	}
	f, err := a.algo(e)
	if err != nil {
		return err
	}
	return flashWrite(e, bin, erase, prog, f, a.enterBDM)
}

// flashWrite is WriteFlash for adapters that erase and program from the host:
// enter puts the ECU in BDM, then an optional erase and the program.
func flashWrite(e *ECU, bin []byte, erase bool, prog progressFn, f flashAlgo, enter func(*ECU) error) error {
	if uint32(len(bin)) != e.FlashSize {
		return fmt.Errorf("file is %d bytes, %s flash is %d", len(bin), e.Name, e.FlashSize)
	}
	if err := enter(e); err != nil {
		return err
	}
	if !erase {
		return f.program(e, bin, prog)
	}
	// One bar for both phases: erase fills the first half, programming the second.
	statusLog("Erasing flash...")
	if err := f.erase(e, func(d uint32) { prog(d / 2) }); err != nil {
		return err
	}
	statusLog("Writing flash...")
	return f.program(e, bin, func(d uint32) { prog(e.FlashSize/2 + d/2) })
}

// verify compares a chunk of flash against want.
func (a *ArduBDM) verify(addr uint32, want []byte) error {
	got, err := a.block(addr, uint32(len(want)))
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("flash verify failed at %08X", addr)
	}
	return nil
}

// ---- AMD 29Fxxx (T7, T8, retrofitted T5.5) ----

// am29 sends three-write command sequences: 0x5555/0x2AAA word addresses
// doubled for the 16 bit bus, the command byte on both lanes so T5.5's paired
// 29F010 chips both see it. Addresses are absolute -- the chips answer at 0
// on every ECU that carries them (T5.5 mirrors its flash there).
func (f *flasher) am29(cmds ...uint16) error {
	for _, c := range cmds {
		for _, w := range [][2]uint32{{0xAAAA, 0xAAAA}, {0x5554, 0x5555}, {0xAAAA, uint32(c)}} {
			if err := f.writeMem(w[0], w[1], 2); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *flasher) resetAM29() error { return f.am29(0xF0F0) }

// eraseAM29 issues chip erase and polls the first word: data polling keeps it
// off 0xFFFF until the chip is done.
func (f *flasher) eraseAM29(e *ECU, prog progressFn) error {
	if err := f.resetAM29(); err != nil {
		return err
	}
	if err := f.am29(0x8080, 0x1010); err != nil {
		f.resetAM29()
		return err
	}
	// Done when word 0 has read 0xFFFF three polls in a row and a spot check
	// of the start, middle and end of the array is all 0xFF: a single 0xFFFF
	// can be stale, and a chip mid-erase answers with toggling status bits.
	deadline := time.Now().Add(am29EraseTimeout)
	start := time.Now()
	for clean := 0; ; {
		v, err := f.readMem(e.FlashAddr, 2)
		if err != nil {
			f.resetAM29()
			return fmt.Errorf("erase poll: %w", err)
		}
		if v == 0xFFFF {
			clean++
		} else {
			clean = 0
		}
		// The chip gives no progress, so show elapsed against a typical erase, capped short of done.
		if p := uint64(e.FlashSize) * uint64(time.Since(start)) / uint64(am29EraseTypical); p < uint64(e.FlashSize)-1 {
			prog(uint32(p))
		}
		if clean >= 3 && f.blankAt(e.FlashAddr) && f.blankAt(e.FlashAddr+e.FlashSize/2) && f.blankAt(e.FlashAddr+e.FlashSize-256) {
			break
		}
		if time.Now().After(deadline) {
			f.resetAM29()
			return errors.New("flash erase timed out")
		}
		time.Sleep(100 * time.Millisecond)
	}
	prog(e.FlashSize)
	return f.resetAM29()
}

// blankAt reports whether the 256 bytes at addr read as erased.
func (f *flasher) blankAt(addr uint32) bool {
	got, err := f.block(addr, 256)
	return err == nil && erased(got)
}

//go:embed am29prog.bin
var am29Driver []byte

// programAM29 runs the CPU32 flash driver (ardubdm/driver/am29prog.s) from
// the ECU's SRAM: per run one block write carries the parameter block plus up
// to am29DrvData bytes, then the target programs them at bus speed and drops
// back into BDM. All-0xFFFF blocks are skipped: programming only clears bits.
func (f *flasher) programAM29(e *ECU, bin []byte, prog progressFn) error {
	if err := f.resetAM29(); err != nil {
		return err
	}
	if err := f.uploadDriver(e, am29Driver); err != nil {
		return err
	}
	noprog := func(uint32) {}
	if err := f.writeSysReg(sysregSR, 0x2700); err != nil { // interrupts off while our code runs
		return err
	}
	blk := make([]byte, arduLoad)
	for done := uint32(0); done < e.FlashSize; {
		n := min(uint32(am29DrvData), e.FlashSize-done)
		data := bin[done : done+n]
		if erased(data) {
			done += n
			prog(done)
			continue
		}
		binary.BigEndian.PutUint32(blk[0:], e.FlashAddr+done)
		binary.BigEndian.PutUint32(blk[4:], 0xAAAA)
		binary.BigEndian.PutUint32(blk[8:], 0x5554)
		binary.BigEndian.PutUint32(blk[12:], am29SWSR)
		binary.BigEndian.PutUint16(blk[16:], uint16(n/2))
		binary.BigEndian.PutUint16(blk[18:], 0)
		copy(blk[am29DrvHeader:], data)
		if err := f.load(e.DrvAddr+am29DrvParams, blk[:am29DrvHeader+n], noprog); err != nil {
			return err
		}
		if _, err := f.RunWaitFor(e.DrvAddr, 2*time.Second); err != nil {
			f.resetAM29()
			return fmt.Errorf("flash driver did not return at %08X: %w", e.FlashAddr+done, err)
		}
		// The driver reports through its parameter block, read back with a block dump.
		res, err := f.block(e.DrvAddr+am29DrvParams, am29DrvHeader)
		if err != nil {
			f.resetAM29()
			return err
		}
		if binary.BigEndian.Uint16(res[18:]) != 0 {
			f.logDriverState(e, done)
			f.resetAM29()
			return fmt.Errorf("flash program failed at %08X", binary.BigEndian.Uint32(res[0:]))
		}
		done += n
		prog(done)
	}
	return f.resetAM29()
}

// logDriverState dumps what the flash driver left behind after a failure:
// its registers, the flash around the failing word, and its parameter block.
func (f *flasher) logDriverState(e *ECU, done uint32) {
	regs := ""
	for i, n := range []string{"D0", "D1", "D2", "D3", "", "", "", "", "A0", "A1", "A2", "A3", "A4"} {
		if n == "" {
			continue
		}
		if r, err := f.readReg(byte(i)); err == nil {
			regs += fmt.Sprintf("%s=%08X ", n, r)
		} else {
			regs += n + "=???????? "
		}
	}
	debugLog("driver regs: %s", regs)
	if fl, err := f.block(e.FlashAddr+done, 16); err == nil {
		debugLog("flash at %08X: % X", e.FlashAddr+done, fl)
	}
	if pb, err := f.block(e.DrvAddr+am29DrvParams, 32); err == nil {
		debugLog("params at %08X: % X", e.DrvAddr+am29DrvParams, pb)
	}
}

// prober is what Identify and Info need from an adapter: reset into BDM,
// halt, resume, and byte/word memory access.
type prober interface {
	Restart() error
	Stop() error
	Run(addr uint32) error
	setFunctionCode(fc uint32) error
	writeMem(addr, val uint32, size int) error
	readMem(addr uint32, size int) (uint32, error)
}

func (a *ArduBDM) Identify() (*ECU, string, error) { return identify(a) }
func (a *ArduBDM) Info() (string, error)           { return info(a) }

// readMem reads a byte (size 1) or a word.
func (a *ArduBDM) readMem(addr uint32, size int) (uint32, error) {
	code, n := byte(cmdReadWord), 4
	if size == 1 {
		code, n = cmdReadByte, 2
	}
	r, err := a.cmd(grpMemory, code, hex32(addr), n)
	if err != nil {
		return 0, err
	}
	return uint32(unhex16(r)), nil
}

func writeAll(p prober, ws ...memWrite) error {
	for _, w := range ws {
		if w.size == 0 {
			time.Sleep(time.Duration(w.val) * time.Millisecond)
			continue
		}
		if err := p.writeMem(w.addr, w.val, w.size); err != nil {
			return err
		}
	}
	return nil
}

// identify works out which ECU is attached from its CPU and flash chips, the
// way Just4Trionic does at connect. Reset into BDM, then: a 68377 module
// configuration register means Trionic 8. Otherwise apply Just4Trionic's
// 68332 prep (boot chip select over 1 MB at 0, byte-lane write selects,
// Vpp on: T5 and T7 both take it) and send AA/55/90: 29F chips need the
// unlock, 28F chips take the final 0x90 alone, both then answer with
// manufacturer and device codes at 0 and 2. Returns the matching ECU table
// entry and a description of the chips.
func identify(p prober) (*ECU, string, error) {
	if err := p.Restart(); err != nil {
		return nil, "", fmt.Errorf("target will not reset into BDM: %w", err)
	}
	if err := p.setFunctionCode(fcSuperData); err != nil {
		return nil, "", err
	}
	mcr, err := p.readMem(0xfffa00, 2)
	if err != nil {
		return nil, "", err
	}
	if mcr&0x7e4f == 0x7e4f { // 68377 MCR after reset, per Just4Trionic
		return ecuByName("Trionic 8"), fmt.Sprintf("MC68377 (MCR %04X)", mcr), nil
	}
	prep := []memWrite{
		w16(0xfffa00, simcrPrep), w8(0xfffa21, sypcrPrep), w16(0xfffa44, 0x3fff),
		w16(0xfffa48, 0x0007), w16(0xfffa4a, 0x6870),
		w16(0xfffa50, 0x0007), w16(0xfffa52, 0x3030),
		w16(0xfffa54, 0x0007), w16(0xfffa56, 0x5030),
		w16(0xfffc14, 0x0040), w8(0xfffc17, 0x40), // Vpp on: 28F chips only answer with it
	}
	if err := writeAll(p, prep...); err != nil {
		return nil, "", err
	}
	time.Sleep(10 * time.Millisecond)
	if err := writeAll(p, w16(0xaaaa, 0xaaaa), w16(0x5554, 0x5555), w16(0xaaaa, 0x9090)); err != nil {
		return nil, "", err
	}
	mfr, err := p.readMem(0, 2)
	if err != nil {
		return nil, "", err
	}
	dev, err := p.readMem(2, 2)
	if err != nil {
		return nil, "", err
	}
	// 29F reset, 28F reset, Vpp off
	if err := writeAll(p, w16(0xaaaa, 0xf0f0), w16(0, 0xffff), w16(0, 0xffff), w16(0xfffc14, 0x0000)); err != nil {
		return nil, "", err
	}
	desc := fmt.Sprintf("flash ID %04X/%04X", mfr, dev)
	// Leave the ECU running its own code with BDM enabled (reset with BKPT
	// held, then go), so a later halt sees the ECU's real setup rather than
	// the probe prep above, and any flash operation can still get in.
	if err := p.Restart(); err == nil {
		_ = p.Run(0)
	}
	type match struct {
		mfr, dev   uint32
		ecu, chips string
	}
	for _, m := range []match{
		{0x0001, 0x22ab, "Trionic 7", "AMD 29F400BB"},
		// The CANdi module's Am29F200B, untested: its chip selects are not the
		// ones this probe sets up, so it may simply not answer.
		{0x0001, 0x2251, "MC68331", "AMD 29F200BT"},
		{0x0001, 0x2257, "MC68331", "AMD 29F200BB"},
		{0x0001, 0x2223, "Trionic 7", "AMD 29F400BT"},
		{0x0101, 0x2020, "Trionic 5.5 (AM29F010 chips)", "2x AMD 29F010"},
		{0x0101, 0xa7a7, "Trionic 5.5 (28F010 chips)", "2x AMD 28F010"},
		{0x8989, 0xb4b4, "Trionic 5.5 (28F010 chips)", "2x Intel 28F010"},
		{0x3131, 0xb4b4, "Trionic 5.5 (28F010 chips)", "2x Catalyst 28F010"},
		{0x0101, 0x2525, "Trionic 5.2", "2x AMD 28F512"},
		{0x8989, 0xb8b8, "Trionic 5.2", "2x Intel 28F512"},
		{0x3131, 0xb8b8, "Trionic 5.2", "2x Catalyst 28F512"},
	} {
		if mfr == m.mfr && dev == m.dev {
			return ecuByName(m.ecu), m.chips + " (" + desc + ")", nil
		}
	}
	return nil, desc, fmt.Errorf("unknown flash chips, %s", desc)
}

// Info decodes the 68332 SIM registers into a readable summary: clock,
// last reset reason, watchdog/bus monitor, and the chip-select memory map.
// It halts the running ECU first so the values are the ECU's own setup; if
// it cannot be halted (BDM not enabled at its last reset) it resets into BDM
// and reports the reset defaults, saying so.
func info(p prober) (string, error) {
	state := "halted, ECU's own setup"
	if err := p.Stop(); err != nil {
		if err := p.Restart(); err != nil {
			return "", fmt.Errorf("target will not enter BDM: %w", err)
		}
		state = "after reset into BDM (reset defaults, the ECU code has not run)"
	}
	if err := p.setFunctionCode(fcSuperData); err != nil {
		return "", err
	}
	type reg struct {
		addr uint32
		size int
	}
	regs := []reg{{0xfffa00, 2}, {0xfffa04, 2}, {0xfffa07, 1}, {0xfffa21, 1}, {0xfffa44, 2}, {0xfffa46, 2}}
	for i := 0; i < 12; i++ { // CSBOOT, CS0..CS10
		regs = append(regs, reg{0xfffa48 + uint32(4*i), 2}, reg{0xfffa4a + uint32(4*i), 2})
	}
	r := make([]uint16, len(regs))
	for i, g := range regs {
		v, err := p.readMem(g.addr, g.size)
		if err != nil {
			return "", err
		}
		r[i] = uint16(v)
	}
	simcr, syncr := r[0], r[1]
	rsr, sypcr := r[2], r[3]
	cspar0, cspar1 := r[4], r[5]
	var b strings.Builder
	fmt.Fprintf(&b, "SIM registers (%s)\n", state)
	if simcr&0x7e4f == 0x7e4f {
		fmt.Fprintf(&b, "  MC68377 (MCR %04X); SIM decode not implemented for it\n", simcr)
		return b.String(), nil
	}
	fsys := syncrHz(syncr)
	fmt.Fprintf(&b, "  SIMCR %04X  SYNCR %04X: CPU clock %.2f MHz\n", simcr, syncr, fsys/1e6)
	reasons := ""
	for bit, name := range map[uint]string{7: "external", 6: "power-on", 5: "software watchdog", 4: "halt (double bus fault)", 2: "loss of clock", 1: "RESET instruction", 0: "test"} {
		if rsr>>bit&1 == 1 {
			reasons += name + " "
		}
	}
	fmt.Fprintf(&b, "  RSR %02X: last reset by %s\n", rsr, strings.TrimSpace(reasons))
	swe, swp, swt := sypcr>>7&1, sypcr>>6&1, sypcr>>4&3
	wd := "off"
	if swe == 1 {
		// The watchdog counts EXTAL (the 32.768 kHz crystal), not the CPU clock (MC68332UM Table 4-4)
		ratio := float64(uint(1)<<(9+2*swt)) * float64(1+511*swp)
		wd = fmt.Sprintf("on, timeout %v", time.Duration(ratio/32768*float64(time.Second)).Round(time.Millisecond))
	}
	bm := "off"
	if sypcr>>2&1 == 1 {
		n := []int{64, 32, 16, 8}[sypcr&3] // system clocks
		bm = fmt.Sprintf("on, %d clocks (%.1f us)", n, float64(n)/fsys*1e6)
	}
	fmt.Fprintf(&b, "  SYPCR %02X: watchdog %s; bus monitor %s; halt monitor %s\n", sypcr, wd, bm, []string{"off", "on"}[sypcr>>3&1])
	fmt.Fprintf(&b, "  chip selects (CSPAR0 %04X CSPAR1 %04X):\n", cspar0, cspar1)
	sizes := []string{"2K", "8K", "16K", "64K", "128K", "256K", "512K", "1M"}
	for i := 0; i < 12; i++ {
		bar, or := r[6+2*i], r[7+2*i]
		name := "CSBOOT"
		pin := cspar0 & 3
		if i > 0 {
			name = fmt.Sprintf("CS%d", i-1)
			if i-1 < 6 {
				pin = cspar0 >> (2 * uint(i)) & 3
			} else {
				pin = cspar1 >> (2 * uint(i-7)) & 3
			}
		}
		byteSel := or >> 13 & 3
		if pin < 2 || byteSel == 0 {
			continue // pin not a chip select, or select disabled
		}
		rw := []string{"?", "read", "write", "read/write"}[or>>11&3]
		bytes := []string{"", "lower byte", "upper byte", "both bytes"}[byteSel]
		dsack := or >> 6 & 0xf
		ws := fmt.Sprintf("%d wait states", dsack)
		if dsack == 14 {
			ws = "fast termination"
		} else if dsack == 15 {
			ws = "external DSACK"
		}
		fmt.Fprintf(&b, "    %-6s %06X size %-4s %-10s %-11s %s\n", name, uint32(bar&0xfff8)<<8, sizes[bar&7], rw, bytes, ws)
	}
	return b.String(), nil
}

// syncrHz is the 68332 system clock a SYNCR value sets, with the 32.768 kHz
// crystal: W bit 15, X bit 14, Y bits 13-8; fsys = 4 * 32768 * (Y+1) * 2^(2W+X).
func syncrHz(syncr uint16) float64 {
	w, x, y := syncr>>15&1, syncr>>14&1, syncr>>8&0x3f
	return 4.0 * 32768 * float64(y+1) * float64(uint(1)<<(2*w+x))
}

// uploadDriver maps the driver RAM, writes drv there and reads it back.
func (f *flasher) uploadDriver(e *ECU, drv []byte) error {
	if e.DrvAddr == 0 {
		return fmt.Errorf("%s: no RAM defined for the flash driver", e.Name)
	}
	for _, w := range e.DrvPrep {
		if err := f.writeMem(w.addr, w.val, w.size); err != nil {
			return err
		}
	}
	if err := f.load(e.DrvAddr, drv, func(uint32) {}); err != nil {
		return err
	}
	got, err := f.block(e.DrvAddr, uint32(len(drv)))
	if err != nil {
		return err
	}
	if !bytes.Equal(got, drv) {
		i := 0
		for i < len(got) && got[i] == drv[i] {
			i++
		}
		return fmt.Errorf("flash driver upload corrupted: block write to %08X reads back wrong from byte %d: want % X got % X",
			e.DrvAddr, i, drv[i:min(i+8, len(drv))], got[i:min(i+8, len(got))])
	}
	return nil
}

func erased(b []byte) bool {
	for _, x := range b {
		if x != 0xFF {
			return false
		}
	}
	return true
}

// ---- 28F010 (original T5) ----
//
// No program/erase engine in these chips: the CPU32 driver in
// ardubdm/driver/am28prog.s does every pulse and verify from the 68332's
// internal RAM. Erase is two passes as Intel requires: program the array to
// 0x0000 (mode 1 with zero data, so it shows progress), then erase pulses over
// the whole chip (mode 2).

//go:embed am28prog.bin
var am28Driver []byte

var am28TimingCheck = true // tests run against a fake port that answers instantly

// resetAM28 puts both chips in read mode: 0xFF twice.
func (f *flasher) resetAM28(e *ECU) error {
	if err := f.writeMem(e.FlashAddr, 0xFFFF, 2); err != nil {
		return err
	}
	return f.writeMem(e.FlashAddr, 0xFFFF, 2)
}

// am28Run uploads one parameter block plus data and runs the driver over
// words data words; data nil reuses what the last run left at +24. Returns
// the header it left behind: address at +0, result at +12, stat at +14.
func (f *flasher) am28Run(e *ECU, mode uint16, addr, end uint32, words int, data []byte, limit time.Duration) ([]byte, error) {
	blk := make([]byte, am28DrvHeader+len(data))
	binary.BigEndian.PutUint32(blk[0:], addr)
	binary.BigEndian.PutUint32(blk[4:], end)
	binary.BigEndian.PutUint16(blk[8:], mode)
	binary.BigEndian.PutUint16(blk[10:], uint16(words))
	if f.d10ms == 0 {
		f.d10us, f.d6us, f.d10ms = am28Delay10us, am28Delay6us, am28Delay10ms
	}
	binary.BigEndian.PutUint16(blk[16:], f.d10us)
	binary.BigEndian.PutUint16(blk[18:], f.d6us)
	binary.BigEndian.PutUint16(blk[20:], f.d10ms)
	copy(blk[am28DrvHeader:], data)
	if err := f.load(e.DrvAddr+am28DrvParams, blk, func(uint32) {}); err != nil {
		return nil, err
	}
	if _, err := f.RunWaitFor(e.DrvAddr, limit); err != nil {
		return nil, fmt.Errorf("flash driver did not return (%s): %w", modeName(mode), err)
	}
	res, err := f.block(e.DrvAddr+am28DrvParams, am28DrvHeader)
	if err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint16(res[12:]) != 0 {
		return res, fmt.Errorf("flash %s failed at %08X", modeName(mode), binary.BigEndian.Uint32(res[0:]))
	}
	return res, nil
}

func modeName(mode uint16) string {
	switch mode {
	case am28ModeProg:
		return "program"
	case am28ModeErase:
		return "erase"
	}
	return "timing"
}

// am28Setup maps the driver RAM, uploads and verifies the driver, and
// calibrates its delay loop: 100 x "10 ms" with the nominal counts is timed
// against the wall clock and the counts scaled so a pulse really is 10 ms.
func (f *flasher) am28Setup(e *ECU) error {
	if err := f.uploadDriver(e, am28Driver); err != nil {
		return err
	}
	if err := f.writeSysReg(sysregSR, 0x2700); err != nil {
		return err
	}
	f.d10us, f.d6us, f.d10ms = am28Delay10us, am28Delay6us, am28Delay10ms
	t := time.Now()
	if _, err := f.am28Run(e, am28ModeTime, 0, 0, 0, nil, 10*time.Second); err != nil {
		return err
	}
	d := time.Since(t)
	if am28TimingCheck && (d < 300*time.Millisecond || d > 5*time.Second) {
		return fmt.Errorf("flash driver timing off (%v for 100 x 10 ms): wrong CPU clock?", d.Round(time.Millisecond))
	}
	if am28TimingCheck {
		scale := float64(time.Second) / float64(d)
		f.d10us = uint16(float64(am28Delay10us) * scale)
		f.d6us = uint16(float64(am28Delay6us) * scale)
		f.d10ms = uint16(float64(am28Delay10ms) * scale)
	}
	debugLog("28F driver delay check: 100 x 10 ms took %v, counts scaled to %d/%d/%d",
		d.Round(time.Millisecond), f.d10us, f.d6us, f.d10ms)
	return nil
}

// programAM28 programs the image block by block through the driver. Blocks
// that are all 0xFF are skipped: on erased flash they are no-ops.
func (f *flasher) programAM28(e *ECU, bin []byte, prog progressFn) error {
	if err := f.resetAM28(e); err != nil {
		return err
	}
	if err := f.am28Setup(e); err != nil {
		return err
	}
	for done := uint32(0); done < e.FlashSize; {
		n := min(uint32(am28DrvData), e.FlashSize-done)
		data := bin[done : done+n]
		if !erased(data) {
			if _, err := f.am28Run(e, am28ModeProg, e.FlashAddr+done, 0, len(data)/2, data, 5*time.Second); err != nil {
				f.resetAM28(e)
				return err
			}
		}
		done += n
		prog(done)
	}
	return f.resetAM28(e)
}

// eraseAM28: program everything to 0x0000, then erase pulses over the chip.
func (f *flasher) eraseAM28(e *ECU, prog progressFn) error {
	if err := f.resetAM28(e); err != nil {
		return err
	}
	if err := f.am28Setup(e); err != nil {
		return err
	}
	// The zeros go up with the first run only: the driver never writes its
	// data area, so later runs just send a new header.
	zeros := make([]byte, am28DrvData)
	for done := uint32(0); done < e.FlashSize; {
		n := min(uint32(am28DrvData), e.FlashSize-done)
		if _, err := f.am28Run(e, am28ModeProg, e.FlashAddr+done, 0, int(n/2), zeros, 5*time.Second); err != nil {
			f.resetAM28(e)
			return fmt.Errorf("pre-erase zero fill: %w", err)
		}
		zeros = nil
		done += n
		prog(done / 2)
	}
	// Pulse phase in 16 address chunks for the progress bar: a pulse only
	// happens when a word fails verify, so the chunking adds almost none.
	// 1000 pulses x 10 ms plus verify reads: allow a generous minute each.
	chunk := e.FlashSize / 16
	for done := uint32(0); done < e.FlashSize; done += chunk {
		res, err := f.am28Run(e, am28ModeErase, e.FlashAddr+done, e.FlashAddr+done+chunk, 0, nil, 60*time.Second)
		if err != nil {
			f.resetAM28(e)
			return err
		}
		if done == 0 {
			debugLog("28F erase: first chunk took %d pulses", 1000-binary.BigEndian.Uint16(res[14:]))
		}
		prog(e.FlashSize/2 + (done+chunk)/2)
	}
	return f.resetAM28(e)
}

// ---- CMFI (MC68F375 on-chip flash, Trionic 8 MCP) ----
//
// The array has no command interface of its own: every program and erase
// pulse is timed by a CPU32 driver, ardubdm/driver/cmfi, vendored from bdmtoy.
// It runs from the MCP's DPTRAM with its parameter tables (CMFI v5.1 at the
// 24 MHz prepT8MCP sets) built in, so it is uploaded as-is and never patched.

//go:embed cpu32cmfi.bin
var cmfiDriver []byte

// setShadow flips CMFIMCR SIE, which swaps the 256-byte shadow row in over the
// bottom of the array.
func (a *ArduBDM) setShadow(on bool) error {
	r, err := a.cmd(grpMemory, cmdReadWord, hex32(cmfiMCR), 4)
	if err != nil {
		return err
	}
	v := unhex16(r)
	if on == (v&cmfiSIE != 0) {
		return nil
	}
	return a.writeMem(cmfiMCR, uint32(v^cmfiSIE), 2)
}

// readCMFI dumps the array and then the shadow row, which the image carries as
// its last 256 bytes -- the layout bdmtoy uses. e can be a part of the image
// that starts in the array.
func (a *ArduBDM) readCMFI(e *ECU, w io.Writer, prog progressFn) error {
	if err := a.setShadow(false); err != nil {
		return err
	}
	end := e.FlashAddr + e.FlashSize
	array := min(end, cmfiArray) - e.FlashAddr
	if err := a.dump(e.FlashAddr, array, w, prog); err != nil {
		return err
	}
	if end <= cmfiArray {
		return nil
	}
	if err := a.setShadow(true); err != nil {
		return err
	}
	err := a.dump(0, end-cmfiArray, w, func(d uint32) { prog(array + d) })
	if serr := a.setShadow(false); err == nil {
		err = serr
	}
	return err
}

// cmfiSetup uploads the driver and initialises it: it installs its own command
// jumps and stack, and must run once before any other command.
func (a *ArduBDM) cmfiSetup(e *ECU) error {
	if err := a.drv().uploadDriver(e, cmfiDriver); err != nil {
		return err
	}
	if err := a.writeSysReg(sysregSR, 0x2700); err != nil { // interrupts off while our code runs
		return err
	}
	return a.cmfiRun(e, cmfiOpInit, 5*time.Second)
}

// cmfiRun starts the driver at op and waits for it to drop back into BDM.
func (a *ArduBDM) cmfiRun(e *ECU, op uint32, limit time.Duration) error {
	if err := a.writeReg(0, op); err != nil {
		return err
	}
	st, err := a.RunWaitFor(e.DrvAddr, limit)
	if err != nil {
		return fmt.Errorf("CMFI driver did not return (%s): %w", cmfiOpName(op), err)
	}
	if st != cmfiOK {
		return fmt.Errorf("CMFI %s failed: %s", cmfiOpName(op), cmfiStatus(st))
	}
	return nil
}

func cmfiOpName(op uint32) string {
	switch op {
	case cmfiOpWrite:
		return "program"
	case cmfiOpErase:
		return "erase"
	}
	return "init"
}

// cmfiStatus decodes the driver's status codes (enum enStatus in cmfi.h).
func cmfiStatus(st uint32) string {
	switch st {
	case 10:
		return "driver saw no data"
	case 11:
		return "offset or length not a multiple of 64"
	case 20:
		return "no programming pulses configured"
	case 21:
		return "pulse limit reached, flash did not verify"
	}
	return fmt.Sprintf("status %d", st)
}

// eraseCMFI erases all eight sectors; the shadow row sits in sector 0.
func (a *ArduBDM) eraseCMFI(e *ECU, prog progressFn) error {
	if err := a.cmfiSetup(e); err != nil {
		return err
	}
	if err := a.writeReg(1, 0xFF); err != nil { // D1: sector bitmask
		return err
	}
	if err := a.cmfiRun(e, cmfiOpErase, cmfiEraseTimeout); err != nil {
		return err
	}
	prog(e.FlashSize)
	return nil
}

// programCMFI writes the image a chunk at a time. Chunk offsets from cmfiArray
// up are the shadow row, which the driver maps back to the bottom of the array
// itself. All-0xFF chunks are skipped: on erased flash they are no-ops.
func (a *ArduBDM) programCMFI(e *ECU, bin []byte, prog progressFn) error {
	if err := a.cmfiSetup(e); err != nil {
		return err
	}
	buf := e.DrvAddr + cmfiBufOffset
	for done := 0; done < len(bin); {
		n := min(cmfiChunk, len(bin)-done)
		if data := bin[done : done+n]; !erased(data) {
			if err := a.load(buf, data, func(uint32) {}); err != nil {
				return err
			}
			for _, r := range []struct {
				n byte
				v uint32
			}{
				{1, uint32(n / 2)}, // D1: words
				{8, uint32(done)},  // A0: offset into the array
				{9, buf},           // A1: source buffer
			} {
				if err := a.writeReg(r.n, r.v); err != nil {
					return err
				}
			}
			if err := a.cmfiRun(e, cmfiOpWrite, cmfiWriteTimeout); err != nil {
				return fmt.Errorf("%w (at %06X)", err, done)
			}
		}
		done += n
		prog(uint32(done))
	}
	return nil
}
