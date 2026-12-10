package bdm

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"testing"
	"time"
)

func hcEnterReplies(f *fakePort) {
	f.in.WriteString("0105\r\n\r" + "\r" + "03D1\r\n\r" + "\r") // av, hf, hs, INITEE
}

func TestHCS12ReadFlash(t *testing.T) {
	f := &fakePort{}
	hcEnterReplies(f)
	e := &ECU{Name: "SID", FlashType: "hcs12", FlashSize: 2 * hcPage, SRAMAddr: 0x4000}
	for off := 0; off < 2*hcPage; off += arduBlock {
		if off%hcPage == 0 {
			f.in.WriteByte(termOK) // PPAGE
		}
		f.in.Write(bytes.Repeat([]byte{byte(off / arduBlock)}, arduBlock))
		f.in.WriteByte(termOK)
	}
	var buf bytes.Buffer
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.ReadFlash(e, &buf, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	sent := f.out.String()
	for _, want := range []string{"hf03D1\rhs\rhB001241\r", "hB00303E\rhD80001000\r", "hDB0001000\rhB00303F\rhD80001000\r"} {
		if !strings.Contains(sent, want) {
			t.Fatalf("sent %q, missing %q", sent, want)
		}
	}
	if buf.Len() != 2*hcPage || buf.Bytes()[hcPage-1] != 3 || buf.Bytes()[hcPage] != 4 {
		t.Fatalf("read %d bytes", buf.Len())
	}
}

func TestHCS12WriteFlash(t *testing.T) {
	img := bytes.Repeat([]byte{0x5A}, hcPage)
	want := hcSumBlocks(img)
	sums := func(s []uint32) string {
		b := make([]byte, 4*len(s))
		for i, v := range s {
			binary.BigEndian.PutUint32(b[4*i:], v)
		}
		return "\r" + strings.Repeat("\r", 5) + "C0\r\n\r" + "0001\r\n\r" + string(b) + "\r"
	}
	before := append([]uint32(nil), want...)
	before[3]++ // only the fourth KiB differs on the target

	f := &fakePort{}
	hcEnterReplies(f)
	f.in.WriteString(sums(before))
	f.in.WriteString("\r\r" + "98\r\n\r" + "\r") // clock divider, FSTAT, readback, driver load
	f.in.WriteString("\r" + strings.Repeat("\r", 7) + "C0\r\n\r" + "0001\r\n\r")
	f.in.WriteString(sums(want))

	e := &ECU{Name: "SID", FlashType: "hcs12", FlashSize: hcPage, SRAMAddr: 0x4000}
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.WriteFlash(e, img, true, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	sent := f.out.String()
	for _, want := range []string{
		"hL24000050\r" + string(hcSumDriver) + "hA4013F\rhA63400\rhA72FF0\rhA32400\rhg\rhxFF01\rha4\rhD34000040\r",
		"hW01001800\rhB010530\rhb0100\r",
		"hW2FF43000\rhW2FF68C00\rhW2FF80400\rhB2FFA3F\rhA72FF0\rhA32000\rhg\r",
	} {
		if !strings.Contains(sent, want) {
			t.Fatalf("sent stream is missing %q", want)
		}
	}
	if strings.Count(sent, "hW2FF6") != 1 {
		t.Fatal("programmed more than the one KiB that differs")
	}
	if f.in.Len() != 0 {
		t.Fatalf("%d reply bytes left over", f.in.Len())
	}
}

func TestHCS12WriteFlashRefusesSecured(t *testing.T) {
	img := bytes.Repeat([]byte{0x5A}, hcPage)
	img[len(img)-0xF1] = 0xFF // FF0F erased: SEC=11
	f := &fakePort{}
	e := &ECU{Name: "SID", FlashType: "hcs12", FlashSize: hcPage, SRAMAddr: 0x4000}
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.WriteFlash(e, img, true, func(uint32) {}); err == nil || f.out.Len() != 0 {
		t.Fatalf("err %v, sent %q", err, f.out.String())
	}
}

func srsEnterReplies(f *fakePort, bdmsts string) {
	f.in.WriteString("0105\r\n\r" + "\r" + "03FF\r\n\r" + "\r" + "\r\r" + bdmsts + "\r\n\r") // av, hf, hs, hL, hA3, hg, hx
}

func TestHCS12ReadSRS(t *testing.T) {
	e := ecuByName(srsName)
	f := &fakePort{}
	srsEnterReplies(f, "80")
	f.in.WriteByte(termOK) // INITEE
	for off := uint32(0); off < e.FlashSize; off += arduBlock {
		if off%hcPage == 0 {
			f.in.WriteByte(termOK) // PPAGE
		}
		f.in.Write(bytes.Repeat([]byte{byte(off / hcPage)}, arduBlock))
		f.in.WriteByte(termOK)
	}
	var buf bytes.Buffer
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.ReadFlash(e, &buf, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	sent := f.out.String()
	for _, want := range []string{
		"hs\rhL1000002F\r" + string(srsKick) + "hA31000\rhg\rhxFF01\rhB001221\r",
		"hB003038\rhD80001000\r", "hB00303F\rhD80001000\r",
	} {
		if !strings.Contains(sent, want) {
			t.Fatalf("sent %q, missing %q", sent, want)
		}
	}
	if buf.Len() != 0x20000 || buf.Bytes()[0x1FFFF] != 7 {
		t.Fatalf("read %d bytes", buf.Len())
	}
}

func TestHCS12SRSWriteFlash(t *testing.T) {
	e := ecuByName(srsName)
	img := bytes.Repeat([]byte{0x5A}, int(e.FlashSize))
	want := hcSumBlocks(img)
	sums := func(s []uint32) string {
		b := make([]byte, 4*len(s))
		for i, v := range s {
			binary.BigEndian.PutUint32(b[4*i:], v)
		}
		return strings.Repeat("\r", 4) + "5A\r\n\r" + string(b) + "\r"
	}
	before := append([]uint32(nil), want...)
	before[0x41]++ // page 3C, 8400

	f := &fakePort{}
	srsEnterReplies(f, "80")
	f.in.WriteString(sums(before))
	f.in.WriteString("\r" + strings.Repeat("\r", 4) + "5A\r\n\r") // load, command, done
	f.in.WriteString(sums(want))
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.WriteFlash(e, img, false, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	sent := f.out.String()
	for _, want := range []string{
		"hs\rhL18000128\r" + string(srsFlash) + "hA31800\rhg\rhxFF01\r",
		"hB140000\rhB140338\rhW14040000\rhB140201\rhb1400\rhD08000200\r",
		"hL04000400\r" + string(img[:0x400]) + "hB140000\rhB14033C\rhW14048400\rhB140202\rhb1400\r",
	} {
		if !strings.Contains(sent, want) {
			t.Fatalf("sent stream is missing %q", want[:min(len(want), 60)])
		}
	}
	if strings.Count(sent, "hB140202") != 1 || f.in.Len() != 0 {
		t.Fatalf("programmed %d KiB, %d reply bytes left", strings.Count(sent, "hB140202"), f.in.Len())
	}
}

func TestHCS12SRSBoardReset(t *testing.T) {
	f := &fakePort{}
	srsEnterReplies(f, "FF")
	a := &ArduBDM{p: f, tmo: time.Second}
	err := a.ReadSRAM(ecuByName(srsName), io.Discard, func(uint32) {})
	if err == nil || !strings.Contains(err.Error(), "BDMSTS FF") {
		t.Fatalf("got %v", err)
	}
}

func TestHCS12SRSRead95320(t *testing.T) {
	e := ecuByName(srsName)
	f := &fakePort{}
	srsEnterReplies(f, "80")
	f.in.WriteString("00\r\n\r" + "5A\r\n\r") // done flag: not yet, then set
	want := bytes.Repeat([]byte{0xA5, 0x3C}, 0x800)
	f.in.Write(want)
	f.in.WriteByte(termOK)
	f.in.WriteString("80\r\n\r")
	var buf bytes.Buffer
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.ReadSRAM(e, &buf, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	sent := f.out.String()
	head := "hs\rhL180000A8\r" + string(srs95320) + "hA31800\rhg\rhxFF01\rhb1400\rhb1400\rhD04001000\rhxFF01\r"
	if !strings.Contains(sent, head) {
		t.Fatalf("sent %q, missing %q", sent, head)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("read %d bytes, not the 95320 image", buf.Len())
	}
}

func TestHCS12SRSWrite95320(t *testing.T) {
	e := ecuByName(srsName)
	img := bytes.Repeat([]byte{0x12, 0x34, 0x56, 0x78}, 0x400)
	f := &fakePort{}
	srsEnterReplies(f, "80")                         // writer started
	f.in.WriteString(strings.Repeat("\r", 4) + "\r") // image in four loads, go flag
	f.in.WriteString("5A\r\n\r" + "00\r\n\r")        // done, status register
	srsEnterReplies(f, "80")                         // reader started
	f.in.WriteString("5A\r\n\r")
	f.in.Write(img)
	f.in.WriteByte(termOK)
	f.in.WriteString("80\r\n\r")
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.WriteSRAM(e, img, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	sent := f.out.String()
	for _, want := range []string{
		"hs\rhL180000E9\r" + string(srs95320w) + "hA31800\rhg\rhxFF01\rhL04000400\r" + string(img[:0x400]),
		"hL10000400\r" + string(img[0xC00:]) + "hB1402A5\rhb1400\rhb1401\r",
		"hL180000A8\r" + string(srs95320) + "hA31800\rhg\rhxFF01\rhb1400\rhD04001000\r",
	} {
		if !strings.Contains(sent, want) {
			t.Fatalf("sent stream is missing %q", want[:min(len(want), 60)])
		}
	}
}

func siuEnterReplies(f *fakePort) {
	f.in.WriteString("0105\r\n\r" + "\r" + "03D2\r\n\r" + "\r" + "\r") // av, hf, hs, INITRM, INITEE
}

func TestHCS12SIUReadEEPROM(t *testing.T) {
	e := ecuByName(siuName)
	f := &fakePort{}
	siuEnterReplies(f)
	f.in.Write(bytes.Repeat([]byte{0x30}, int(e.SRAMSize)))
	f.in.WriteByte(termOK)
	var buf bytes.Buffer
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.ReadSRAM(e, &buf, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	if want := "hs\rhB001039\rhB001241\rhD40000800\r"; !strings.Contains(f.out.String(), want) {
		t.Fatalf("sent %q, missing %q", f.out.String(), want)
	}
	if buf.Len() != 0x800 {
		t.Fatalf("read %d bytes", buf.Len())
	}
}

func TestHCS12SIUWriteFlash(t *testing.T) {
	e := ecuByName(siuName)
	img := bytes.Repeat([]byte{0x5A}, int(e.FlashSize))
	want := hcSumBlocks(img)
	sums := func(s []uint32) string {
		b := make([]byte, 4*len(s))
		for i, v := range s {
			binary.BigEndian.PutUint32(b[4*i:], v)
		}
		return "\r" + strings.Repeat("\r", 5) + "C0\r\n\r" + "0001\r\n\r" + string(b) + "\r"
	}
	before := append([]uint32(nil), want...)
	before[0x41]++ // page 3C, 8400

	f := &fakePort{}
	siuEnterReplies(f)
	f.in.WriteString(sums(before))
	f.in.WriteString("\r\r" + "98\r\n\r" + "\r") // clock divider, FSTAT, readback, driver load
	f.in.WriteString("\r" + strings.Repeat("\r", 7) + "C0\r\n\r" + "0001\r\n\r")
	f.in.WriteString(sums(want))
	a := &ArduBDM{p: f, tmo: time.Second}
	if err := a.WriteFlash(e, img, true, func(uint32) {}); err != nil {
		t.Fatal(err)
	}
	sent := f.out.String()
	for _, want := range []string{
		"hs\rhB001039\rhB001241\r",
		"hA40838\rhA63400\rhA72FF0\rhA32400\rhg\r",
		"hL20000092\r" + string(hcKibDriver),
		"hW2FF43000\rhW2FF68400\rhW2FF80400\rhB2FFA3C\rhA72FF0\rhA32000\rhg\r",
	} {
		if !strings.Contains(sent, want) {
			t.Fatalf("sent stream is missing %q", want[:min(len(want), 60)])
		}
	}
	if strings.Contains(sent, string(hcFlashDriver)) || strings.Count(sent, "hW2FF6") != 1 || f.in.Len() != 0 {
		t.Fatalf("wrong driver or %d KiB programmed, %d reply bytes left", strings.Count(sent, "hW2FF6"), f.in.Len())
	}
}
