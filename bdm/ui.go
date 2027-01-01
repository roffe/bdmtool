// Package bdm is BDM Tool -- reads and writes SAAB Trionic (and Volvo CEM) ECU
// flash over BDM using a CombiAdapter, USB BDM, USB BDM MkII, ardubdm or bdmtoy -- as
// a Fyne widget, so it runs standalone (the bdmtool command) or inside
// another app such as txlogger.
package bdm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/roffe/bdmtool/v3/icons"
)

// Adapter is the BDM transport the UI drives. The three adapters the stock
// BDM Tool supported speak three different protocols; see combi.go and
// usbbdm.go. ardubdm.go and bdmtoy.go add two more.
type Adapter interface {
	Close()
	Version() (major, minor byte, err error)
	Stop() error
	Reset() error
	ReadFlash(e *ECU, w io.Writer, prog progressFn) error
	EraseFlash(e *ECU, prog progressFn) error
	WriteFlash(e *ECU, bin []byte, erase bool, prog progressFn) error
	ReadSRAM(e *ECU, w io.Writer, prog progressFn) error
	WriteSRAM(e *ECU, snap []byte, prog progressFn) error
}

// Identifier is implemented by adapters that can tell which ECU is attached
// and describe its MCU setup.
type Identifier interface {
	Info() (string, error)
	Identify() (*ECU, string, error)
}

type adapterDef struct {
	name   string
	open   func() (Adapter, error)
	serial bool // opened on the port in the Port field instead
}

const arduName = "ArduBDM"

var adapters = []adapterDef{
	{name: "CombiAdapter", open: openCombi},
	{name: "USB BDM", open: opener(OpenBDM)},
	{name: "USB BDM MkII", open: opener(OpenBDM2)},
	{name: "bdmtoy", open: opener(OpenToy)},
	{name: arduName, serial: true},
}

func opener[T Adapter](open func() (T, error)) func() (Adapter, error) {
	return func() (Adapter, error) {
		a, err := open()
		if err != nil {
			return nil, err
		}
		return a, nil
	}
}

// Config is what the host app hands BDM Tool.
type Config struct {
	Window fyne.Window // dialogs open over it
	// File pickers. Called on the UI thread; they call fn on the UI thread
	// with the chosen path, and not at all on cancel. Pluggable because the
	// host may wrap the dialog (txlogger shows it from a child process).
	OpenFile func(ext string, fn func(path string))
	SaveFile func(name, ext string, fn func(path string))
	OnExit   func() // the Exit button
}

// UI is BDM Tool's main panel. Call Disconnect when it goes away so the
// adapter is released.
// ponytail: adapters log through package globals (debugLog/statusLog), so
// one UI per process; make them UI fields if a host ever needs two.
type UI struct {
	widget.BaseWidget
	cfg     *Config
	win     fyne.Window
	content fyne.CanvasObject
	c       Adapter
	busy    atomic.Bool
	lent    bool // disconnected for another program (share.go) until it reclaims

	adapter     *canvas.Text
	adapterSel  *widget.Select
	port        *portEntry
	portRow     *fyne.Container
	status      *canvas.Text
	prog        *widget.ProgressBar
	ecuSel      *widget.Select
	sramTitle   *widget.Label
	sramItem    *fyne.MenuItem
	menu        *fyne.MainMenu
	identifyBtn *widget.Button
	erase       *widget.Check
	verify      *widget.Check
	probe       *widget.Check
	readBtn     *widget.Button
	eraseBtn    *widget.Button
	writeBtn    *widget.Button
	connectBtn  *widget.Button
	ops         []*widget.Button

	logText   strings.Builder
	logLabel  *widget.Label
	logScroll *container.Scroll
	logFile   *os.File
}

// New builds BDM Tool's panel; it is ready to drop into a window.
func New(cfg *Config) *UI {
	u := &UI{cfg: cfg, win: cfg.Window}
	u.content = u.build()
	u.ExtendBaseWidget(u)
	// ponytail: never closed, unbuffered writes so the OS closing it at exit loses nothing
	f, err := os.OpenFile("ui.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		u.logf("ui.log: %v", err)
	}
	u.logFile = f
	return u
}

func (u *UI) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(u.content)
}

// Menu is BDM Tool's main menu. The firmware upload and About entries live
// only here, so an embedding host that wants them merges in Items[1:].
func (u *UI) Menu() *fyne.MainMenu {
	item := func(label string, action func()) *fyne.MenuItem {
		return fyne.NewMenuItem(label, action)
	}
	flash := fyne.NewMenuItem("Flash memory", nil)
	flash.ChildMenu = fyne.NewMenu("",
		item("Read...", u.readFlash), item("Erase", u.eraseFlash), item("Write...", u.writeFlash))
	u.sramItem = fyne.NewMenuItem(u.ramLabel(), nil)
	u.sramItem.ChildMenu = fyne.NewMenu("", item("Read...", u.readSRAM), item("Write...", u.writeSRAM))

	u.menu = fyne.NewMainMenu(
		fyne.NewMenu("File",
			item("Connect", u.toggleConnect),
			fyne.NewMenuItemSeparator(),
			flash, u.sramItem,
			fyne.NewMenuItemSeparator(),
			item("Reset", u.resetMCU),
			item("Stop", u.stopMCU),
		),
		fyne.NewMenu("Firmware",
			u.ardubdmMenu(),
			u.bdmtoyMenu(),
			u.combiMenu(),
		),
		fyne.NewMenu("Help", item("About BDM Tool...", u.about)),
	)
	return u.menu
}

func (u *UI) build() fyne.CanvasObject {
	u.adapter = canvas.NewText("Disconnected", theme.Color(theme.ColorNamePrimary))
	u.adapter.TextStyle = fyne.TextStyle{Bold: true}
	u.status = canvas.NewText("Idle", theme.Color(theme.ColorNamePrimary))
	u.prog = widget.NewProgressBar()
	// Blank instead of "0%" while idle. The bar always keeps its slot in the
	// status strip: hiding it changed the content's minimum height, which
	// forced a window resize and cost us the menu bar.
	u.prog.TextFormatter = func() string {
		if u.prog.Value == 0 {
			return ""
		}
		return fmt.Sprintf("%.0f%%", u.prog.Value*100)
	}
	u.connectBtn = widget.NewButton("Connect", u.toggleConnect)

	prefs := fyne.CurrentApp().Preferences()
	u.port = newPortEntry()
	u.port.SetText(prefs.String("bdmtool.port"))
	u.portRow = container.NewBorder(nil, nil, widget.NewLabel("Port:"), nil, u.port)
	adapterNames := make([]string, len(adapters))
	for i, a := range adapters {
		adapterNames[i] = a.name
	}
	u.adapterSel = widget.NewSelect(adapterNames, func(name string) {
		prefs.SetString("bdmtool.adapter", name)
		u.portRow.Hidden = !adapters[u.adapterSel.SelectedIndex()].serial
		u.portRow.Refresh()
	})
	saved := prefs.String("bdmtool.adapter")
	if port, ok := strings.CutPrefix(saved, "ardubdm on "); ok { // 3.0.13 and older
		saved = arduName
		u.port.SetText(port)
	}
	// SetSelected ignores names not in the list, so fall back to the first.
	u.adapterSel.SetSelected(saved)
	if u.adapterSel.SelectedIndex() < 0 {
		u.adapterSel.SetSelectedIndex(0)
	}

	names := make([]string, len(ECUs))
	for i, e := range ECUs {
		names[i] = e.Name
	}
	u.sramTitle = bold("SRAM")
	u.ecuSel = widget.NewSelect(names, func(name string) {
		prefs.SetString("bdmtool.ecu", name)
		u.sramTitle.SetText(u.ramLabel())
		if u.sramItem != nil {
			u.sramItem.Label = u.ramLabel()
			u.menu.Refresh()
		}
	})
	u.ecuSel.PlaceHolder = " "
	u.ecuSel.SetSelected(prefs.String("bdmtool.ecu"))

	u.identifyBtn = widget.NewButton("Identify ECU", u.identify)
	u.ops = append(u.ops, u.identifyBtn)

	u.erase = widget.NewCheck("Erase before writing", nil)
	u.erase.SetChecked(true)
	u.verify = widget.NewCheck("Verify after writing", nil)
	u.probe = widget.NewCheck("Wait for pogo pin probe", nil)

	u.logLabel = widget.NewLabel("")
	u.logLabel.Selectable = true
	u.logLabel.TextStyle = fyne.TextStyle{Monospace: true}
	// Wrap, and scroll both ways: a vertical-only scroll adopts its content's
	// width as a minimum, so one long log line would widen the whole window.
	u.logLabel.Wrapping = fyne.TextWrapWord
	u.logScroll = container.NewScroll(u.logLabel)
	u.logScroll.SetMinSize(fyne.NewSize(0, 70))

	u.readBtn = u.opButton("Read", "readflash", u.readFlash)
	u.eraseBtn = u.opButton("Erase", "eraseflash", u.eraseFlash)
	u.writeBtn = u.opButton("Write", "writeflash", u.writeFlash)
	flash := group(bold("Flash memory"), container.NewGridWithColumns(3, u.readBtn, u.eraseBtn, u.writeBtn))
	sram := group(u.sramTitle, container.NewGridWithColumns(2,
		u.opButton("Read", "readsram", u.readSRAM),
		u.opButton("Write", "writesram", u.writeSRAM),
	))
	mcu := group(bold("MCU control"), container.NewGridWithColumns(2,
		u.opButton("Reset", "reset", u.resetMCU),
		u.opButton("Stop", "stop", u.stopMCU),
	))

	ctrl := group(bold(""), container.NewGridWithRows(1,
		widget.NewButton("Exit", func() {
			if u.cfg.OnExit != nil {
				u.cfg.OnExit()
			}
		}),
	))

	u.setOps(false)

	head := container.NewVBox(
		container.NewBorder(nil, nil, widget.NewLabel("Adapter:"), u.connectBtn, u.adapterSel),
		u.portRow,
		container.NewBorder(nil, nil, nil, u.probe, container.NewPadded(u.adapter)),
		widget.NewSeparator(),
		u.identifyBtn,
		container.NewBorder(nil, nil, widget.NewLabel("ECU type:"), nil, u.ecuSel),
		container.NewGridWithColumns(2, u.erase, u.verify),
		container.NewGridWithColumns(2, flash, sram),
		// The right cell mirrors the group box's own padding + title row so the
		// Exit button lines up with the MCU buttons beside it.
		container.NewGridWithColumns(2, mcu, ctrl),
	)
	foot := container.NewVBox(widget.NewSeparator(),
		container.NewBorder(nil, u.status, nil, nil, u.prog))
	// Padded so the group boxes keep the same margin as the rows above them;
	// widget.Card draws edge to edge otherwise.
	return container.NewBorder(head, foot, nil, nil, u.logScroll)
}

// group draws a titled panel, the closest Fyne gets to a Win32 group box.
func group(title *widget.Label, content fyne.CanvasObject) fyne.CanvasObject {
	return widget.NewCard("", "", container.NewVBox(title, content))
}

func bold(s string) *widget.Label {
	return widget.NewLabelWithStyle(s, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
}

func (u *UI) about() {
	dialog.ShowCustom("About BDM Tool", "Close", container.NewVBox(
		widget.NewLabelWithStyle("BDM Tool", fyne.TextAlignCenter, fyne.TextStyle{Bold: true}),
		widget.NewLabel("Go/Fyne port by Joakim \"Roffe\" Karlsson."),
		widget.NewLabel("Original BDM Tool v2.13 by Janis Silins, 2009-2016."),
		widget.NewLabel("Portions of code from BDM v0.90, Scott Howard, 1992."),
		widget.NewLabel("For non-commercial use only."),
	), u.win)
}

func (u *UI) resetMCU() {
	a := u.hcs12()
	u.run("Reset MCU", 1, func(progressFn) error {
		if a != nil {
			return a.hcReset()
		}
		return u.c.Reset()
	})
}

func (u *UI) stopMCU() {
	a := u.hcs12()
	var e *ECU
	if a != nil {
		e = &ECUs[u.ecuSel.SelectedIndex()]
	}
	u.run("Stop MCU", 1, func(progressFn) error {
		if a != nil {
			return a.hcStop(e)
		}
		return u.c.Stop()
	})
}

// hcs12 is the connected ArduBDM when an HCS12 target is selected. Those
// must never see CPU32 commands: the HCS12 cable puts them onto BKGD.
func (u *UI) hcs12() *ArduBDM {
	if i := u.ecuSel.SelectedIndex(); i < 0 || !ECUs[i].hcs12() {
		return nil
	}
	a, _ := u.c.(*ArduBDM)
	return a
}

// ramLabel names what the SRAM buttons reach on the selected ECU.
func (u *UI) ramLabel() string {
	if i := u.ecuSel.SelectedIndex(); i >= 0 && ECUs[i].hcs12() {
		return "EEPROM"
	}
	return "SRAM"
}

func (u *UI) opButton(label, iconName string, tapped func()) *widget.Button {
	b := widget.NewButtonWithIcon(label, icons.Get(iconName), tapped)
	u.ops = append(u.ops, b)
	return b
}

func (u *UI) setOps(enabled bool) {
	for _, b := range u.ops {
		if enabled {
			b.Enable()
		} else {
			b.Disable()
		}
	}
}

// =====================
// connection
// =====================

func (u *UI) toggleConnect() {
	if u.c != nil {
		u.Disconnect()
		return
	}
	if !u.busy.CompareAndSwap(false, true) {
		return
	}
	def := adapters[max(u.adapterSel.SelectedIndex(), 0)]
	open, name := def.open, def.name
	if def.serial {
		port := strings.TrimSpace(u.port.Text)
		if port == "" {
			u.busy.Store(false)
			dialog.ShowError(errors.New("pick the port the ArduBDM is on"), u.win)
			return
		}
		fyne.CurrentApp().Preferences().SetString("bdmtool.port", port)
		open = opener(func() (*ArduBDM, error) { return OpenArdu(port) })
		name += " on " + port
	}
	u.connectBtn.Disable()
	setText(u.adapter, "Connecting...")
	// Off the UI thread: opening probes the hardware and can take seconds.
	go func() {
		c, err := open()
		var major, minor byte
		var verr error
		if err == nil {
			major, minor, verr = c.Version()
		}
		fyne.Do(func() {
			u.busy.Store(false)
			u.connectBtn.Enable()
			if err != nil {
				setText(u.adapter, "Disconnected")
				dialog.ShowError(err, u.win)
				u.logf("%v", err)
				return
			}
			u.c = c
			debugLog = u.logf
			statusLog = func(t string) { fyne.Do(func() { setText(u.status, t) }) }
			if verr != nil {
				u.logf("firmware version unavailable: %v", verr)
				setText(u.adapter, "Connected")
			} else {
				setText(u.adapter, fmt.Sprintf("Connected (firmware v%d.%d)", major, minor))
				name = fmt.Sprintf("%s v%d.%d", name, major, minor)
			}
			u.connectBtn.SetText("Disconnect")
			u.adapterSel.Disable()
			u.port.Disable()
			u.setOps(true)
			u.logf("%s connected", name)
		})
	}()
}

func (u *UI) Disconnect() {
	if u.c == nil {
		return
	}
	u.c.Close()
	u.c = nil
	setText(u.adapter, "Disconnected")
	u.connectBtn.SetText("Connect")
	u.adapterSel.Enable()
	u.port.Enable()
	u.setOps(false)
	u.logf("Disconnected")
}

// =====================
// operations
// =====================

// identify asks the adapter which ECU is attached and selects it.
func (u *UI) identify() {
	if u.hcs12() != nil {
		dialog.ShowInformation("BDM Tool", "Identify only reads CPU32 ECUs. If this is not an HCS12 ECU, pick another ECU type first.", u.win)
		return
	}
	id, ok := u.c.(Identifier)
	if !ok {
		dialog.ShowInformation("BDM Tool", "This adapter cannot identify the ECU", u.win)
		return
	}
	u.run("Identify ECU", 1, func(progressFn) error {
		info, err := id.Info()
		if err != nil {
			return err
		}
		u.logf("%s", strings.TrimRight(info, "\n"))
		e, chips, err := id.Identify()
		if err != nil {
			return err
		}
		fyne.Do(func() {
			u.ecuSel.SetSelected(e.Name)
			u.logf("Identified %s: %s", e.Name, chips)
		})
		return nil
	})
}

func (u *UI) ecu() *ECU {
	i := u.ecuSel.SelectedIndex()
	if i < 0 {
		dialog.ShowInformation("BDM Tool", "ECU type not selected", u.win)
		return nil
	}
	e := &ECUs[i]
	if _, ardu := u.c.(*ArduBDM); e.hcs12() && u.c != nil && !ardu {
		dialog.ShowInformation("BDM Tool", e.Name+" needs an ArduBDM", u.win)
		return nil
	}
	if _, ardu := u.c.(*ArduBDM); e.FlashType == "cmfi" && u.c != nil && !ardu {
		dialog.ShowInformation("BDM Tool", e.Name+" needs an ArduBDM", u.win)
		return nil
	}
	return e
}

// run executes fn on a worker goroutine, feeding the progress bar and
// re-enabling the buttons when it finishes.
func (u *UI) run(name string, total uint32, fn func(progressFn) error) {
	if u.c != nil {
		u.work(name, total, fn)
	}
}

// work is run without the need for a connected adapter.
func (u *UI) work(name string, total uint32, fn func(progressFn) error) {
	if !u.busy.CompareAndSwap(false, true) {
		return
	}
	//u.setOps(false)
	setText(u.status, name+"...")
	u.prog.SetValue(0)

	step := max(total/100, 1)
	start := time.Now()
	go func() {
		log.Println("starting", name)
		last := uint32(0)
		err := fn(func(done uint32) {
			if done-last < step && done < total {
				return
			}
			last = done
			v := float64(done) / float64(total)
			fyne.Do(func() { u.prog.SetValue(v) })
		})
		fyne.Do(func() {
			u.busy.Store(false)
			u.setOps(u.c != nil)
			u.prog.SetValue(0)
			if errors.Is(err, errProbeCancelled) {
				setText(u.status, "Idle")
				u.logf("%s: %v", name, err)
				return
			}
			if err != nil {
				setText(u.status, "Failed")
				u.logf("%s failed: %v", name, err)
				dialog.ShowError(err, u.win)
				return
			}
			setText(u.status, "Idle")
			u.logf("Completed in %s", time.Since(start).Round(time.Second))
		})
	}()
}

// probed runs fn with a probe that waits for contact. btn cancels the waiting,
// and sounds tell how it goes: both eyes are on the probe.
func (u *UI) probed(btn *widget.Button, name string, e *ECU, fn func(*probe, progressFn) error) {
	label, tapped := btn.Text, btn.OnTapped
	c := u.c
	u.run(name, e.FlashSize, func(p progressFn) error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		waiting := func(on bool) {
			fyne.Do(func() {
				if on {
					btn.OnTapped = cancel
					btn.SetText("Cancel")
				} else {
					btn.OnTapped = tapped
					btn.SetText(label)
				}
			})
		}
		err := fn(&probe{c: c, e: e, name: name, ctx: ctx, waiting: waiting}, p)
		switch {
		case err == nil:
			beep(beepDone)
		case !errors.Is(err, errProbeCancelled):
			beep(beepFail)
		}
		return err
	})
}

func (u *UI) readFlash() {
	e := u.ecu()
	if e == nil {
		return
	}
	u.save("flash.bin", ".bin", func(path string) {
		if u.probe.Checked {
			u.probed(u.readBtn, "Read flash", e, func(pr *probe, p progressFn) error {
				return saveTo(path, func(w io.Writer) error {
					data, err := pr.read(p)
					if err != nil {
						return err
					}
					_, err = w.Write(data)
					return err
				})
			})
			return
		}
		u.run("Read flash", e.FlashSize, func(p progressFn) error {
			return saveTo(path, func(w io.Writer) error { return u.c.ReadFlash(e, w, p) })
		})
	})
}

func (u *UI) readSRAM() {
	e := u.ecu()
	if e == nil {
		return
	}
	name, ext := "sram.ram", ".ram"
	if e.hcs12() {
		name, ext = "eeprom.bin", ".bin"
	}
	u.save(name, ext, func(path string) {
		u.run("Read "+u.ramLabel(), e.SRAMSize, func(p progressFn) error {
			return saveTo(path, func(w io.Writer) error { return u.c.ReadSRAM(e, w, p) })
		})
	})
}

func (u *UI) writeSRAM() {
	e := u.ecu()
	if e == nil {
		return
	}
	ext := ".ram"
	if e.hcs12() {
		ext = ".bin"
	}
	u.open(ext, func(snap []byte) {
		u.run("Write "+u.ramLabel(), e.SRAMSize, func(p progressFn) error {
			return u.c.WriteSRAM(e, snap, p)
		})
	})
}

func (u *UI) eraseFlash() {
	e := u.ecu()
	if e == nil {
		return
	}
	dialog.ShowConfirm("Erase flash",
		"Current contents of flash memory will be lost!\nDo you want to continue?",
		func(ok bool) {
			switch {
			case !ok:
			case u.probe.Checked:
				u.probed(u.eraseBtn, "Erase flash", e, (*probe).erase)
			default:
				u.run("Erase flash", e.FlashSize, func(p progressFn) error {
					return u.c.EraseFlash(e, p)
				})
			}
		}, u.win)
}

func (u *UI) writeFlash() {
	e := u.ecu()
	if e == nil {
		return
	}
	u.open(".bin", func(bin []byte) {
		id, ok := u.c.(Identifier)
		if !ok || !e.trionic5() || u.probe.Checked { // with a probe the chips are checked on contact
			u.confirmWrite(e, bin)
			return
		}
		// T5 boxes get fitted with bigger flash chips, so size the write from
		// the chips rather than the selection, as bdmtoy does: a T5.2 image
		// written as 128 KB at 0x60000 onto 28F010s leaves the half the CPU
		// boots from blank.
		u.run("Checking flash chips", 1, func(progressFn) error {
			found, chips, err := id.Identify()
			if err != nil {
				return err
			}
			if !found.trionic5() {
				return fmt.Errorf("%s selected, but the flash chips say %s: %s", e.Name, found.Name, chips)
			}
			fyne.Do(func() {
				u.logf("Flash chips: %s", chips)
				if found != e {
					u.logf("Writing as %s to match the chips", found.Name)
					u.ecuSel.SetSelected(found.Name)
				}
				u.confirmWrite(found, bin)
			})
			return nil
		})
	})
}

// confirmWrite fits bin to e's flash, asks, then writes and verifies.
func (u *UI) confirmWrite(e *ECU, bin []byte) {
	if m := mirror(bin, e.FlashSize); len(m) != len(bin) && !e.hcs12() {
		u.logf("File is %d bytes, repeated %dx to fill %s flash", len(bin), len(m)/len(bin), e.Name)
		bin = m
	}
	if uint32(len(bin)) != e.FlashSize {
		dialog.ShowError(fmt.Errorf("file is %d bytes, %s flash is %d",
			len(bin), e.Name, e.FlashSize), u.win)
		return
	}
	dialog.ShowConfirm("Write flash",
		"Current contents of flash memory will be lost!\nDo you want to continue?",
		func(ok bool) {
			if !ok {
				return
			}
			erase, verify := u.erase.Checked, u.verify.Checked
			if u.probe.Checked {
				u.probed(u.writeBtn, "Write flash", e, func(pr *probe, p progressFn) error {
					return pr.write(bin, erase, p)
				})
				return
			}
			u.run("Write flash", e.FlashSize, func(p progressFn) error {
				if err := u.c.WriteFlash(e, bin, erase, p); err != nil {
					return err
				}
				if !verify {
					return nil
				}
				u.logf("Verifying...")
				var buf bytes.Buffer
				if err := u.c.ReadFlash(e, &buf, p); err != nil {
					return err
				}
				if !bytes.Equal(buf.Bytes(), bin) {
					return errVerify
				}
				return nil
			})
		}, u.win)
}

var errVerify = errors.New("verify failed: flash contents differ from file")

// open asks for a source file and hands its contents to fn.
func (u *UI) open(ext string, fn func([]byte)) {
	u.cfg.OpenFile(ext, func(path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			dialog.ShowError(err, u.win)
			return
		}
		fn(data)
	})
}

// save asks for a target file and hands its path to fn, which writes it with saveTo.
func (u *UI) save(name, ext string, fn func(path string)) {
	u.cfg.SaveFile(name, ext, func(path string) {
		if !strings.HasSuffix(strings.ToLower(path), ext) {
			path += ext
		}
		fn(path)
	})
}

// saveTo has fn write a file next to path that replaces path once it is
// complete, so a failed read leaves an earlier dump alone.
func saveTo(path string, fn func(io.Writer) error) error {
	part := path + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	bw := bufio.NewWriter(f)
	if err = fn(bw); err == nil {
		err = bw.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(part, path)
	}
	if err != nil {
		_ = os.Remove(part)
	}
	return err
}

func (u *UI) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	ts := time.Now().Format("2006-01-02 15:04:05.000")
	write := func() {
		if u.logFile != nil {
			fmt.Fprintf(u.logFile, "%s %s\n", ts, line)
		}
		if u.logText.Len() > 0 {
			u.logText.WriteString("\n")
		}
		u.logText.WriteString(line)
		u.logLabel.SetText(u.logText.String())
		u.logScroll.ScrollToBottom()
	}
	if fyne.CurrentApp() != nil && u.busy.Load() {
		fyne.Do(write)
		return
	}
	write()
}

func setText(t *canvas.Text, s string) {
	t.Text = s
	t.Refresh()
}
