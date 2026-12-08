package bdm

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"

	"fyne.io/fyne/v2"
)

// ShareAddr is where a running BDM Tool listens for other programs that want the adapter it holds, such
// as ardubdm's tools/bdmcmd.py. One command a line, answered "ok" or "err <reason>":
//
//	reset    reset the target, as the Reset button does
//	release  disconnect, so another program can open the port
//	reclaim  connect again after a release
//
// A command waits for nothing: it fails while an operation runs. Localhost only.
const ShareAddr = "127.0.0.1:47201"

// Share starts listening on ShareAddr. It fails when the address is taken, by another BDM Tool for one.
func (u *UI) Share() error {
	l, err := net.Listen("tcp", ShareAddr)
	if err != nil {
		return err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go u.serveShare(c)
		}
	}()
	return nil
}

func (u *UI) serveShare(c net.Conn) {
	defer c.Close()
	s := bufio.NewScanner(c)
	for s.Scan() {
		var err error
		switch cmd := strings.TrimSpace(s.Text()); cmd {
		case "reset":
			err = u.shareReset()
		case "release":
			err = u.shareRelease()
		case "reclaim":
			u.shareReclaim()
		default:
			err = fmt.Errorf("unknown command %q", cmd)
		}
		if err != nil {
			fmt.Fprintf(c, "err %v\n", err)
		} else {
			fmt.Fprintln(c, "ok")
		}
	}
}

var errBusy = errors.New("BDM Tool is busy with an operation")

func (u *UI) shareReset() error {
	if !u.busy.CompareAndSwap(false, true) {
		return errBusy
	}
	defer u.busy.Store(false)
	var c Adapter
	var a *ArduBDM
	fyne.DoAndWait(func() { c, a = u.c, u.hcs12() })
	if c == nil {
		return errors.New("BDM Tool is not connected")
	}
	var err error
	if a != nil {
		err = a.hcReset()
	} else {
		err = c.Reset()
	}
	fyne.Do(func() {
		if err != nil {
			u.logf("Reset from another program failed: %v", err)
		} else {
			u.logf("Reset from another program")
		}
	})
	return err
}

func (u *UI) shareRelease() error {
	if !u.busy.CompareAndSwap(false, true) {
		return errBusy
	}
	defer u.busy.Store(false)
	fyne.DoAndWait(func() {
		if u.c == nil {
			return
		}
		u.Disconnect()
		u.lent = true
		setText(u.adapter, "Lent to another program")
		u.logf("Adapter lent to another program")
	})
	return nil
}

func (u *UI) shareReclaim() {
	fyne.DoAndWait(func() {
		if u.lent && u.c == nil {
			u.lent = false
			u.toggleConnect()
		}
	})
}
