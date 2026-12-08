package bdm

import (
	"bytes"
	"crypto/md5"
	"io"
	"os"
	"slices"
	"testing"
	"time"
)

// TestHardwareIdentify talks to a real adapter: ARDUBDM_PORT=/dev/ttyUSB5 go test -run Hardware -v
func TestHardwareIdentify(t *testing.T) {
	port := os.Getenv("ARDUBDM_PORT")
	if port == "" {
		t.Skip("set ARDUBDM_PORT to run against an adapter")
	}
	a, err := OpenArdu(port)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	info, err := a.Info()
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + info)
	e, chips, err := a.Identify()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %s", e.Name, chips)
}

// TestHardwareHCS12 reads a SID's EEPROM and flash. With HCS12_WRITE=<image> it writes that image
// to the flash instead: only the KiBs whose checksums differ, checked by checksum afterwards; the
// EEPROM is never written:
// ARDUBDM_HCS12_PORT=/dev/serial/by-id/... [HCS12_WRITE=sid.bin] go test -run HardwareHCS12 -v
// Its own variable: TestHardwareIdentify would put CPU32 commands on BKGD.
func TestHardwareHCS12(t *testing.T) {
	port := os.Getenv("ARDUBDM_HCS12_PORT")
	if port == "" {
		t.Skip("set ARDUBDM_HCS12_PORT to run against an ArduBDM on a SID")
	}
	a, err := OpenArdu(port)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	e := ecuByName("Saab SID (HCS12)")
	if path := os.Getenv("HCS12_WRITE"); path != "" {
		img, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		debugLog = t.Logf
		start := time.Now()
		if err := a.WriteFlash(e, img, false, func(uint32) {}); err != nil {
			t.Fatalf("write: %v", err)
		}
		t.Logf("wrote and verified %s in %s", path, time.Since(start).Round(time.Millisecond))
		return
	}
	for _, r := range []struct {
		name string
		read func(*ECU, io.Writer, progressFn) error
	}{{"EEPROM", a.ReadSRAM}, {"flash", a.ReadFlash}} {
		var buf bytes.Buffer
		start := time.Now()
		if err := r.read(e, &buf, func(uint32) {}); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		t.Logf("%s: %d bytes in %s, md5 %x", r.name, buf.Len(), time.Since(start).Round(time.Millisecond), md5.Sum(buf.Bytes()))
		if r.name == "flash" { // the checksum routine against what was just read, still in BDM
			start = time.Now()
			sums, err := a.hcSums(e)
			if err != nil {
				t.Fatal(err)
			}
			if want := hcSumBlocks(buf.Bytes()); !slices.Equal(sums, want) {
				t.Fatalf("target checksums differ from the read: %08X vs %08X", sums[0], want[0])
			}
			t.Logf("checksums of %d KiB on the target match the read, %s", len(sums), time.Since(start).Round(time.Millisecond))
		}
	}
}
