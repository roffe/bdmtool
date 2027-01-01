package bdm

type tone struct{ hz, ms int }

var (
	beepStart = tone{1000, 120}
	beepDone  = tone{1600, 500}
	beepLost  = tone{600, 250}
	beepFail  = tone{250, 900}
)

// beep plays t without waiting for it. A variable so tests stay silent.
var beep = func(t tone) { go playTone(t) }
