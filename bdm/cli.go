package bdm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// CLIOps is the usage text for Run's operations.
const CLIOps = `Operations, run in order on one connection:
  read FILE         flash to FILE
  write FILE        FILE to flash (Trionic: erases first; HCS12: only the KiBs that differ)
  verify FILE       read flash and compare it with FILE
  erase             erase flash
  read-sram FILE    SRAM (HCS12: the EEPROM) to FILE
  write-sram FILE   FILE to SRAM (HCS12: the EEPROM)
  info              decode the MCU setup and identify the flash (CPU32 adapters that can)
  stop              halt the MCU
  reset             reset the MCU and let it run`

// Run is BDM Tool without its window: it opens the adapter (an ArduBDM when only port is
// given), runs ops in order and reports progress on stderr. ecu is an ECU type from the list,
// matched without case, or any part of one name.
func Run(adapter, port, ecu string, ops []string) error {
	var e *ECU
	if ecu != "" {
		var err error
		if e, err = findECU(ecu); err != nil {
			return err
		}
	}
	c, name, err := openCLI(adapter, port)
	if err != nil {
		return err
	}
	defer c.Close()
	if major, minor, err := c.Version(); err == nil {
		name = fmt.Sprintf("%s, firmware %d.%d", name, major, minor)
	}
	fmt.Fprintln(os.Stderr, name)
	debugLog = func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	statusLog = func(s string) { fmt.Fprintln(os.Stderr, s) }

	hc, _ := c.(*ArduBDM)
	if e != nil && e.hcs12() && hc == nil {
		return fmt.Errorf("%s needs an ArduBDM", e.Name)
	}
	for len(ops) > 0 {
		op := ops[0]
		ops = ops[1:]
		arg := func() (string, error) {
			if len(ops) == 0 {
				return "", fmt.Errorf("%s needs a file", op)
			}
			f := ops[0]
			ops = ops[1:]
			return f, nil
		}
		needECU := func() error {
			if e == nil {
				return fmt.Errorf("%s needs -ecu", op)
			}
			return nil
		}
		start := time.Now()
		switch op {
		case "read", "read-sram", "verify":
			f, err := arg()
			if err == nil {
				err = needECU()
			}
			if err != nil {
				return err
			}
			var buf bytes.Buffer
			if op == "read-sram" {
				err = c.ReadSRAM(e, &buf, progress(op, e.SRAMSize))
			} else {
				err = c.ReadFlash(e, &buf, progress(op, e.FlashSize))
			}
			if err != nil {
				return fmt.Errorf("%s: %w", op, err)
			}
			if op == "verify" {
				want, err := os.ReadFile(f)
				if err != nil {
					return err
				}
				if !bytes.Equal(buf.Bytes(), mirror(want, e.FlashSize)) {
					return fmt.Errorf("verify: flash differs from %s", f)
				}
			} else if err := os.WriteFile(f, buf.Bytes(), 0o644); err != nil {
				return err
			}
		case "write", "write-sram":
			f, err := arg()
			if err == nil {
				err = needECU()
			}
			if err != nil {
				return err
			}
			data, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			if op == "write-sram" {
				err = c.WriteSRAM(e, data, progress(op, e.SRAMSize))
			} else {
				if !e.hcs12() {
					data = mirror(data, e.FlashSize)
				}
				err = c.WriteFlash(e, data, true, progress(op, e.FlashSize))
			}
			if err != nil {
				return fmt.Errorf("%s: %w", op, err)
			}
		case "erase":
			if err := needECU(); err != nil {
				return err
			}
			if err := c.EraseFlash(e, progress(op, e.FlashSize)); err != nil {
				return fmt.Errorf("erase: %w", err)
			}
		case "info":
			id, ok := c.(Identifier)
			if !ok || e != nil && e.hcs12() {
				return errors.New("info: needs a CPU32 ECU on an adapter that can identify it")
			}
			info, err := id.Info()
			if err != nil {
				return fmt.Errorf("info: %w", err)
			}
			fmt.Print(info)
			found, chips, err := id.Identify()
			if err != nil {
				return fmt.Errorf("identify: %w", err)
			}
			fmt.Printf("%s: %s\n", found.Name, chips)
		case "reset", "stop":
			var err error
			switch {
			case e != nil && e.hcs12() && op == "reset":
				err = hc.hcReset()
			case e != nil && e.hcs12():
				err = hc.hcStop(e)
			case op == "reset":
				err = c.Reset()
			default:
				err = c.Stop()
			}
			if err != nil {
				return fmt.Errorf("%s: %w", op, err)
			}
		default:
			return fmt.Errorf("unknown operation %q\n%s", op, CLIOps)
		}
		fmt.Fprintf(os.Stderr, "%s done in %s\n", op, time.Since(start).Round(time.Millisecond))
	}
	return nil
}

func openCLI(adapter, port string) (Adapter, string, error) {
	if adapter == "" && port != "" || strings.EqualFold(adapter, arduName) {
		if port == "" {
			return nil, "", errors.New("ArduBDM needs -port")
		}
		a, err := OpenArdu(port)
		return a, arduName + " on " + port, err
	}
	var names []string
	for _, d := range adapters {
		if strings.EqualFold(d.name, adapter) {
			c, err := d.open()
			return c, d.name, err
		}
		names = append(names, d.name)
	}
	return nil, "", fmt.Errorf("-adapter %q: one of %s, or -port for an ArduBDM", adapter, strings.Join(names, ", "))
}

func findECU(name string) (*ECU, error) {
	var found []*ECU
	for i := range ECUs {
		n := strings.ToLower(ECUs[i].Name)
		if n == strings.ToLower(name) {
			return &ECUs[i], nil
		}
		if strings.Contains(n, strings.ToLower(name)) {
			found = append(found, &ECUs[i])
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	var names []string
	for _, e := range ECUs {
		names = append(names, e.Name)
	}
	return nil, fmt.Errorf("-ecu %q matches %d types: %s", name, len(found), strings.Join(names, ", "))
}

// progress prints whole percents of total on stderr, ending the line at 100.
func progress(op string, total uint32) progressFn {
	last := -1
	return func(done uint32) {
		if p := int(uint64(done) * 100 / uint64(max(total, 1))); p != last {
			last = p
			fmt.Fprintf(os.Stderr, "\r%s %3d%%", op, p)
			if p >= 100 {
				fmt.Fprintln(os.Stderr)
			}
		}
	}
}
