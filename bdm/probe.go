package bdm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	probeBlock  = 1024 // read to judge the contact; a multiple of every adapter's transfer block
	probeSteady = time.Second
	probePoll   = 100 * time.Millisecond
	probeMinVDD = 2.5     // V: under a 3.3 V target's supply, over what a floating pin 9 shows
	probeRewind = 0x10000 // read again after a slip: pins can lift one by one, DSO first reads as zeros
)

var (
	errProbeCancelled = errors.New("cancelled")
	errProbeEnough    = errors.New("enough read")
)

// probe runs flash operations through a hand-held pogo pin probe: they start
// once the contact is steady and pick up again after a slip.
type probe struct {
	c       Adapter
	e       *ECU
	name    string
	ctx     context.Context // cancels the waiting, never a running operation
	waiting func(bool)
	steady  bool // the last operation succeeded, so the probe is still on
}

// firstBlock keeps probeBlock bytes and stops a read that goes on past them.
type firstBlock []byte

func (b *firstBlock) Write(p []byte) (int, error) {
	n := min(len(p), probeBlock-len(*b))
	*b = append(*b, p[:n]...)
	if n < len(p) {
		return n, errProbeEnough
	}
	return n, nil
}

// contact resets the ECU into BDM and returns the first block of its flash.
func (p *probe) contact() ([]byte, error) {
	if a, ok := p.c.(interface{ VDD() (float64, error) }); ok {
		if v, err := a.VDD(); err == nil && v < probeMinVDD {
			return nil, fmt.Errorf("VDD %.2f V", v)
		}
	}
	part := *p.e
	if !part.hcs12() { // its first page follows from the size
		part.FlashSize = probeBlock
	}
	var b firstBlock
	if err := p.c.ReadFlash(&part, &b, func(uint32) {}); err != nil && !errors.Is(err, errProbeEnough) {
		return nil, err
	}
	if len(bytes.Trim(b, "\x00")) == 0 {
		return nil, errors.New("flash reads as zeros")
	}
	return b, nil
}

// wait returns once the first block has read the same for probeSteady.
func (p *probe) wait() error {
	p.waiting(true)
	defer p.waiting(false)
	var last []byte
	var since time.Time
	var lost error
	gone := 0
	for {
		b, err := p.contact()
		switch {
		case err != nil:
			last, lost = nil, err
			why := "no BDM contact"
			if strings.HasPrefix(err.Error(), "VDD") {
				why = err.Error()
			}
			statusLog("Hold the probe on the pads (" + why + ")")
			if _, _, verr := p.c.Version(); verr == nil {
				gone = 0
			} else if gone++; gone == 3 {
				return fmt.Errorf("adapter does not answer: %w", verr)
			}
		case !bytes.Equal(b, last):
			last, since = b, time.Now()
			statusLog("Contact, hold still...")
		case time.Since(since) >= probeSteady && p.ctx.Err() == nil:
			return nil
		}
		select {
		case <-p.ctx.Done():
			if lost != nil {
				debugLog("Last contact error: %v", lost)
			}
			return errProbeCancelled
		case <-time.After(probePoll):
		}
	}
}

// run waits for contact and runs op, again after every slip. An op that fails
// twice with the contact still good has another problem, and its error is returned.
func (p *probe) run(op func() error) error {
	for failed := false; ; {
		if !p.steady {
			if err := p.wait(); err != nil {
				return err
			}
			beep(beepStart)
		}
		p.steady = false
		statusLog(p.name + "...")
		err := op()
		if err == nil {
			p.steady = true
			return nil
		}
		if _, cerr := p.contact(); cerr == nil {
			if failed {
				return err
			}
			failed = true
		}
		debugLog("Interrupted: %v", err)
		beep(beepLost)
	}
}

// read returns the whole flash, continuing after a slip a little before where it stopped.
func (p *probe) read(prog progressFn) ([]byte, error) {
	var buf bytes.Buffer
	err := p.run(func() error {
		from := max(0, buf.Len()&^(probeRewind-1)-probeRewind)
		buf.Truncate(from)
		if from > 0 {
			debugLog("Continuing at %d KB", from/1024)
		}
		part := *p.e
		part.FlashAddr += uint32(from)
		part.FlashSize -= uint32(from)
		return p.c.ReadFlash(&part, &buf, func(done uint32) { prog(uint32(from) + done) })
	})
	return buf.Bytes(), err
}

func (p *probe) erase(prog progressFn) error {
	return p.change(func() error { return p.c.EraseFlash(p.e, prog) })
}

// write programs bin, from the start after a slip, and reads it back.
func (p *probe) write(bin []byte, erase bool, prog progressFn) error {
	err := p.change(func() error {
		if id, ok := p.c.(Identifier); ok && p.e.trionic5() {
			found, chips, err := id.Identify()
			if err != nil {
				return err
			}
			if found != p.e {
				return fmt.Errorf("%s selected, but the flash chips say %s: %s", p.e.Name, found.Name, chips)
			}
		}
		return p.c.WriteFlash(p.e, bin, erase, prog)
	})
	if err != nil {
		return err
	}
	debugLog("Verifying...")
	p.name = "Verifying flash"
	got, err := p.read(prog)
	if err != nil {
		return fmt.Errorf("written, but not verified: %w", err)
	}
	if !bytes.Equal(got, bin) {
		return errVerify
	}
	return nil
}

// change is run for an op that alters the flash, which a cancel after a slip leaves half done.
func (p *probe) change(op func() error) error {
	started := false
	err := p.run(func() error {
		started = true
		return op()
	})
	if started && errors.Is(err, errProbeCancelled) {
		return errors.New("cancelled halfway: the flash is incomplete, write it again before using the ECU")
	}
	return err
}
