package bdm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// flaky is an ECU on a hand-held probe: contact is there except while down is
// above zero, and a transfer slips once it passes slipAt.
type flaky struct {
	flash  []byte
	down   int // contact attempts left that fail
	slipAt int // flash offset, 0 = never
	broken bool
	writes int
	starts []uint32 // offsets of reads longer than a contact check
	gone   bool
}

var errSlip = errors.New("not in BDM")

func (f *flaky) Close()       {}
func (f *flaky) Stop() error  { return nil }
func (f *flaky) Reset() error { return nil }
func (f *flaky) Version() (byte, byte, error) {
	if f.gone {
		return 0, 0, errNoResponse
	}
	return 1, 7, nil
}
func (f *flaky) up() error {
	if f.gone {
		return errNoResponse
	}
	if f.down > 0 {
		f.down--
		return errSlip
	}
	return nil
}
func (f *flaky) ReadFlash(e *ECU, w io.Writer, prog progressFn) error {
	if err := f.up(); err != nil {
		return err
	}
	if e.FlashSize > probeBlock {
		f.starts = append(f.starts, e.FlashAddr)
	}
	for off := e.FlashAddr; off < e.FlashAddr+e.FlashSize; off += 256 {
		if f.slipAt > 0 && int(off) >= f.slipAt {
			f.slipAt, f.down = 0, 5
			return errSlip
		}
		if _, err := w.Write(f.flash[off : off+256]); err != nil {
			return err
		}
	}
	return nil
}
func (f *flaky) EraseFlash(*ECU, progressFn) error { return f.up() }
func (f *flaky) WriteFlash(_ *ECU, bin []byte, _ bool, _ progressFn) error {
	f.writes++
	if f.broken {
		return errors.New("sector does not erase")
	}
	if f.slipAt > 0 {
		copy(f.flash, bin[:f.slipAt])
		f.slipAt, f.down = 0, 5
		return errSlip
	}
	copy(f.flash, bin)
	return nil
}
func (f *flaky) ReadSRAM(*ECU, io.Writer, progressFn) error { return nil }
func (f *flaky) WriteSRAM(*ECU, []byte, progressFn) error   { return nil }

func image(seed byte) []byte {
	b := make([]byte, 0x80000)
	for i := range b {
		b[i] = byte(i>>8) ^ byte(i) ^ seed
	}
	return b
}

// probing runs fn in fake time with a probe on f and the T7's 512 KB flash.
func probing(t *testing.T, f *flaky, fn func(t *testing.T, p *probe, cancel func())) {
	old := beep
	beep = func(tone) {}
	defer func() { beep = old }()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fn(t, &probe{c: f, e: ecuByName("Trionic 7"), ctx: ctx, waiting: func(bool) {}}, cancel)
	})
}

func noProg(uint32) {}

func TestProbeRead(t *testing.T) {
	f := &flaky{flash: image(1), down: 20, slipAt: 0x51200}
	probing(t, f, func(t *testing.T, p *probe, _ func()) {
		start := time.Now()
		got, err := p.read(noProg)
		if err != nil || !bytes.Equal(got, f.flash) {
			t.Fatalf("read %d bytes, %v", len(got), err)
		}
		if len(f.starts) != 2 || f.starts[1] != 0x40000 {
			t.Fatalf("reads started at %X, want 0 and 40000", f.starts)
		}
		if d := time.Since(start); d < 2*probeSteady {
			t.Fatalf("started without steady contact, %s", d)
		}
	})
}

func TestProbeWrite(t *testing.T) {
	img := image(2)
	f := &flaky{flash: image(1), slipAt: 0x20000}
	probing(t, f, func(t *testing.T, p *probe, _ func()) {
		if err := p.write(img, true, noProg); err != nil || f.writes != 2 || !bytes.Equal(f.flash, img) {
			t.Fatalf("%d writes, %v", f.writes, err)
		}
	})
	f = &flaky{flash: image(1), broken: true}
	probing(t, f, func(t *testing.T, p *probe, _ func()) {
		if err := p.write(img, true, noProg); err == nil || f.writes != 2 {
			t.Fatalf("a failure with good contact: %d writes, %v", f.writes, err)
		}
	})
}

func TestProbeCancel(t *testing.T) {
	f := &flaky{flash: image(1), down: 1 << 30}
	probing(t, f, func(t *testing.T, p *probe, cancel func()) {
		time.AfterFunc(3*time.Second, cancel)
		if _, err := p.read(noProg); !errors.Is(err, errProbeCancelled) {
			t.Fatal(err)
		}
	})
	// Cancelled after a slip in a write, the user has to hear the flash is half done.
	f = &flaky{flash: image(1), slipAt: 0x20000}
	probing(t, f, func(t *testing.T, p *probe, cancel func()) {
		time.AfterFunc(probeSteady+300*time.Millisecond, cancel)
		if err := p.write(image(2), true, noProg); err == nil || errors.Is(err, errProbeCancelled) {
			t.Fatal(err)
		}
	})
	probing(t, &flaky{gone: true}, func(t *testing.T, p *probe, _ func()) {
		if _, err := p.read(noProg); !errors.Is(err, errNoResponse) {
			t.Fatal(err)
		}
	})
}

func TestProbeRefusesZeros(t *testing.T) {
	p := &probe{c: &flaky{flash: make([]byte, 0x80000)}, e: ecuByName("Trionic 7")}
	if _, err := p.contact(); err == nil {
		t.Fatal("a dead DSO pin passed as contact")
	}
}

func TestArduVDD(t *testing.T) {
	f := &fakePort{}
	f.in.WriteString("VDD 0.19V, FREEZE 0, RESET 1, BKPT 1, DSO 0, GAP 0, RETRIES 0, DUMPUS 0\r\n\r")
	if v, err := (&ArduBDM{p: f, tmo: time.Second}).VDD(); err != nil || v != 0.19 {
		t.Fatal(v, err)
	}
}

func TestSaveTo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flash.bin")
	put := func(s string, fail error) error {
		return saveTo(path, func(w io.Writer) error {
			_, _ = io.WriteString(w, s)
			return fail
		})
	}
	if err := put("good", nil); err != nil {
		t.Fatal(err)
	}
	if err := put("bad", errSlip); err != errSlip {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "good" {
		t.Fatalf("a failed read left %q", b)
	}
	if m, _ := filepath.Glob(path + ".*"); m != nil {
		t.Fatal("left behind", m)
	}
}

// A read continued after a slip asks only for the rest of the image.
func TestPartialReads(t *testing.T) {
	f := &fakePort{}
	body := func(n int) {
		for done := 0; done < n; done += arduBlock {
			f.in.Write(make([]byte, min(arduBlock, n-done)))
			f.in.WriteByte(termOK)
		}
	}
	f.in.WriteString("4800\r\n\r")
	body(0x10000)
	f.in.WriteString("4800\r\n\r\r")
	body(cmfiShadow)
	f.in.WriteString("6800\r\n\r\r")
	a := &ArduBDM{p: f, tmo: time.Second}
	var buf bytes.Buffer
	last := uint32(0)
	e := &ECU{FlashType: "cmfi", FlashAddr: 0x30000, FlashSize: 0x10100}
	if err := a.readCMFI(e, &buf, func(d uint32) { last = d }); err != nil || buf.Len() != 0x10100 || last != 0x10100 {
		t.Fatalf("MCP: %d bytes, progress %X, %v", buf.Len(), last, err)
	}
	if s := f.out.String(); !strings.Contains(s, "mD000300001000\r") || !strings.Contains(s, "mD000000000100\r") || strings.Contains(s, "mD000200001000\r") {
		t.Fatalf("MCP: sent %q", s)
	}

	f = &fakePort{}
	hcEnterReplies(f)
	f.in.WriteByte(termOK) // PPAGE
	body(hcPage)
	a, buf = &ArduBDM{p: f, tmo: time.Second}, bytes.Buffer{}
	e = &ECU{Name: "SID", FlashType: "hcs12", FlashAddr: hcPage, FlashSize: hcPage, SRAMAddr: 0x4000}
	if err := a.hcReadFlash(e, &buf, func(d uint32) { last = d }); err != nil || buf.Len() != hcPage || last != hcPage {
		t.Fatalf("SID: %d bytes, progress %X, %v", buf.Len(), last, err)
	}
	if s := f.out.String(); !strings.Contains(s, "hB00303F\r") || strings.Contains(s, "hB00303E\r") {
		t.Fatalf("SID: sent %q", s)
	}
}
