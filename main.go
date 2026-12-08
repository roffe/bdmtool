// BDM Tool -- reads and writes SAAB Trionic (and Volvo CEM) ECU flash over
// BDM using a CombiAdapter, USB BDM, USB BDM MkII, ardubdm or bdmtoy. A Go/Fyne replacement
// for Janis Silins' BDM Tool. The tool itself is package bdm; this is the
// standalone window around it.
package main

import (
	"errors"
	"flag"
	"fmt"
	"image/png"
	"os"

	"fyne.io/fyne/v2"
	fyneapp "fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/driver/software"

	"github.com/roffe/bdmtool/v3/bdm"
	"github.com/roffe/bdmtool/v3/icons"
	"github.com/roffe/browse"
)

func main() {
	shot := flag.String("screenshot", "", "write a PNG of the main window to this path and exit")
	port := flag.String("port", "", "command line: the ArduBDM's serial port")
	adapter := flag.String("adapter", "", "command line: CombiAdapter, USB BDM, USB BDM MkII or bdmtoy (not needed with -port)")
	ecu := flag.String("ecu", "", "command line: ECU type as in the window's list, or a unique part of it (\"sid\", \"trionic 7\")")
	server := flag.Bool("server", false, "listen on "+bdm.ShareAddr+" for other programs (ardubdm's bdmcmd.py) to reset the target or borrow the adapter")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s                     opens the window\n       %s [flags] op [file] ...  runs ops without it\n\n", os.Args[0], os.Args[0])
		flag.PrintDefaults()
		fmt.Fprintln(flag.CommandLine.Output(), "\n"+bdm.CLIOps)
	}
	flag.Parse()
	if flag.NArg() > 0 {
		if err := bdm.Run(*adapter, *port, *ecu, flag.Args()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	a := fyneapp.NewWithID("com.roffe.bdmtool")
	meta := a.Metadata()
	title := fmt.Sprintf("BDM tool %s build %d", meta.Version, meta.Build)
	w := a.NewWindow(title)
	ui := bdm.New(&bdm.Config{
		Window: w,
		OpenFile: func(ext string, fn func(string)) {
			pick(w, browse.OpenFile, browse.Options{Title: "Open " + ext[1:] + " file", Filters: filter(ext)}, fn)
		},
		SaveFile: func(name, ext string, fn func(string)) {
			pick(w, browse.SaveFile, browse.Options{Title: "Save " + ext[1:] + " file", Name: name, Filters: filter(ext)}, fn)
		},
		OnExit: w.Close,
	})
	if *shot != "" {
		if err := screenshot(ui, *shot); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *server {
		if err := ui.Share(); err != nil {
			fmt.Fprintln(os.Stderr, "server:", err)
		}
	}
	w.SetContent(ui)
	w.SetMainMenu(ui.Menu())
	w.Canvas().AddShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyD, Modifier: fyne.KeyModifierControl},
		func(fyne.Shortcut) { ui.CombiDumpWindow() })
	w.SetIcon(icons.Get("app"))
	w.Resize(fyne.NewSize(470, 500))
	w.SetOnClosed(ui.Disconnect)
	w.ShowAndRun()
}

func filter(ext string) []browse.Filter {
	return []browse.Filter{{Name: ext[1:] + " files", Extensions: []string{ext}}}
}

// pick runs a native file dialog off the UI thread and hands the path to fn.
// The window stays live meanwhile; ops are guarded by UI.busy.
func pick(w fyne.Window, run func(browse.Options) (string, error), o browse.Options, fn func(string)) {
	go func() {
		path, err := run(o)
		fyne.Do(func() {
			switch {
			case err == nil:
				fn(path)
			case !errors.Is(err, browse.ErrCancelled):
				dialog.ShowError(err, w)
			}
		})
	}()
}

// screenshot renders the main window offscreen to a PNG (README material):
// `bdmtool -screenshot screenshot.png`. The GL front-buffer readback in
// Canvas().Capture() comes back blank on Wayland/Xvfb, so use the software
// painter; it skips the menu bar but needs no display at all.
func screenshot(ui fyne.CanvasObject, path string) error {
	c := software.NewCanvas()
	c.SetContent(ui)
	c.Resize(fyne.NewSize(470, 500))
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, c.Capture())
}
