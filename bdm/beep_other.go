//go:build !windows

package bdm

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
)

// playTone plays t with the first sound player found, or not at all.
func playTone(t tone) {
	for _, player := range []string{"pw-play", "paplay", "aplay", "afplay"} {
		path, err := exec.LookPath(player)
		if err != nil {
			continue
		}
		f, err := os.CreateTemp("", "bdmtool-*.wav")
		if err != nil {
			return
		}
		defer os.Remove(f.Name())
		_, err = f.Write(wav(t))
		if cerr := f.Close(); err != nil || cerr != nil {
			return
		}
		if exec.Command(path, f.Name()).Run() == nil {
			return
		}
	}
}

// wav is t as a mono 16-bit WAV file, faded at both ends so it doesn't click.
func wav(t tone) []byte {
	const rate = 44100
	n := rate * t.ms / 1000
	pcm := make([]int16, n)
	for i := range pcm {
		fade := min(1, float64(min(i, n-i))/(rate/200))
		pcm[i] = int16(12000 * fade * math.Sin(2*math.Pi*float64(t.hz)*float64(i)/rate))
	}
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+2*n))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, struct {
		Size          uint32
		Format, Chans uint16
		Rate, Bytes   uint32
		Align, Bits   uint16
	}{16, 1, 1, rate, 2 * rate, 2, 16})
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(2*n))
	_ = binary.Write(&b, binary.LittleEndian, pcm)
	return b.Bytes()
}
