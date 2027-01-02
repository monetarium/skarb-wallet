package trading

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// fakeRepair is libwallet's side of a repair.
type fakeRepair struct {
	rmu     sync.Mutex
	states  map[string]libwallet.WalletRepair
	wrong   bool // the startup password
	repairs []string
	answer  func() (bool, error)
}

func (f *fakeRepair) VerifyStartupPassphrase(string) error {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	if f.wrong {
		return errors.New(utils.ErrInvalidPassphrase)
	}
	return nil
}

func (f *fakeRepair) TradingWalletRepair(symbol string) libwallet.WalletRepair {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	return f.states[symbol]
}

func (f *fakeRepair) RepairTradingWallet(symbol, startupPass string) (bool, error) {
	f.rmu.Lock()
	f.repairs = append(f.repairs, symbol+" "+startupPass)
	answer := f.answer
	f.rmu.Unlock()
	if answer == nil {
		return true, nil
	}
	return answer()
}

func (f *fakeRepair) asked() []string {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	return slices.Clone(f.repairs)
}

func setRepair(f *fakeRepair, coin string, s libwallet.WalletRepair) {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.states = map[string]libwallet.WalletRepair{coin: s}
}

// TestRepairDialog: a repair needs the password and is asked for once; the
// dialog can be closed while it runs; a refusal shows in it and can be tried
// again; the end closes it.
func TestRepairDialog(t *testing.T) {
	f := new(fakeRepair)
	l := testPage(t, &fakeCoins{}, values.StrInfo).Load
	changed := make(chan struct{}, 10)
	open := func() (*repairModal, *modalWindow) {
		win := new(modalWindow)
		m := newRepairModal(l, f, "BTC", func() { changed <- struct{}{} })
		m.OnAttachedToNavigator(win)
		return m, win
	}
	handle := func(m *repairModal) { m.Handle(layout.Context{Ops: new(op.Ops)}) }
	confirm := func(m *repairModal, pass string) {
		m.startup.Editor.SetText(pass)
		handle(m)
		m.btnConfirm.Click()
		handle(m)
	}
	busy := func(m *repairModal) bool { m.mu.Lock(); defer m.mu.Unlock(); return m.busy }
	closed := func(win *modalWindow) int { win.mu.Lock(); defer win.mu.Unlock(); return win.dismissed }

	m, win := open()
	drawn := strings.Join(drawnText(m, 900), " ")
	for _, want := range []string{"Repair the BTC wallet", "about 10 minutes", "Keep Skarb open", "complete only after", "backup"} {
		if !strings.Contains(drawn, want) {
			t.Errorf("the dialog does not say %q: %s", want, drawn)
		}
	}
	confirm(m, "")
	if m.btnConfirm.Enabled() || len(f.asked()) != 0 {
		t.Error("no password: a repair is asked for, or its button is on")
	}

	// A wrong password is the field's error.
	f.wrong = true
	confirm(m, "wrong")
	waitFor(t, "the wrong password hangs", func() bool { return !busy(m) })
	handle(m)
	if len(f.asked()) != 0 || !m.startup.HasError() {
		t.Errorf("a wrong password: asked %q, field error %v", f.asked(), m.startup.HasError())
	}
	f.wrong = false
	m.startup.Editor.SetText("pas")
	handle(m)
	if m.startup.HasError() {
		t.Error("the wrong password's error stays while another is typed")
	}

	// Refused, then repaired, in the same dialog.
	answer := make(chan error)
	f.answer = func() (bool, error) { err := <-answer; return err == nil, err }
	confirm(m, "pass")
	if m.startup.Editor.Text() != "" {
		t.Error("the password stays in the field")
	}
	waitFor(t, "not asked for", func() bool { return len(f.asked()) == 1 })
	confirm(m, "pass")
	if len(f.asked()) != 1 || m.btnConfirm.Enabled() || m.btnCancel.Text != "Close" {
		t.Errorf("while it runs: asked %q, button on %v, the other %q", f.asked(), m.btnConfirm.Enabled(), m.btnCancel.Text)
	}
	answer <- fmt.Errorf("x: %w", libwallet.ErrTradingWalletInUse)
	waitFor(t, "no refusal", func() bool { return !busy(m) })
	if drawn := strings.Join(drawnText(m, 900), " "); !strings.Contains(drawn, "Another program is using the files of the BTC wallet") || closed(win) != 0 {
		t.Errorf("refused, closed %d: %s", closed(win), drawn)
	}
	waitFor(t, "the page is not read again after a refusal", func() bool { return len(changed) == 1 })
	<-changed
	confirm(m, "pass")
	waitFor(t, "not tried again", func() bool { return len(f.asked()) == 2 })
	answer <- nil
	waitFor(t, "not closed at its end", func() bool { return closed(win) == 1 })
	m.btnCancel.Click()
	handle(m)
	if closed(win) != 1 {
		t.Errorf("a click after the end closes again: %d times", closed(win))
	}
	<-changed
	if got := f.asked(); got[1] != "BTC pass" {
		t.Errorf("asked for %q", got)
	}
	if msg, ok := l.Toast.Message(); !ok || msg != values.StringF(values.StrWalletRepaired, "BTC") {
		t.Errorf("repaired: %q, success %v", msg, ok)
	}

	// Closed while it runs: its end closes nothing more, and the page reads anew.
	m, win = open()
	confirm(m, "pass")
	waitFor(t, "not asked for", func() bool { return len(f.asked()) == 3 })
	m.btnCancel.Click()
	handle(m)
	if closed(win) != 1 {
		t.Error("it cannot be closed while the repair runs")
	}
	answer <- nil
	<-changed
	waitFor(t, "no end", func() bool { return !busy(m) })
	if closed(win) != 1 {
		t.Errorf("closed %d times", closed(win))
	}
	m, _ = open()
	confirm(m, "pass")
	waitFor(t, "not asked for", func() bool { return len(f.asked()) == 4 })
	m.btnCancel.Click()
	handle(m)
	answer <- fmt.Errorf("x: %w", libwallet.ErrTradingWalletInUse)
	waitFor(t, "a refusal after the close is lost", func() bool {
		msg, ok := l.Toast.Message()
		return msg == values.StringF(values.StrRepairInUse, "BTC") && !ok
	})
}

// TestRepairDialogEnds: a wallet that only had to be opened is told so, a dialog
// closed forgets the password typed, and LTC's names its own time.
func TestRepairDialogEnds(t *testing.T) {
	f := &fakeRepair{answer: func() (bool, error) { return false, nil }}
	l := testPage(t, &fakeCoins{}, values.StrInfo).Load
	m := newRepairModal(l, f, "LTC", func() {})
	m.OnAttachedToNavigator(new(modalWindow))
	handle := func() { m.Handle(layout.Context{Ops: new(op.Ops)}) }
	if drawn := strings.Join(drawnText(m, 900), " "); !strings.Contains(drawn, "about 45 minutes") {
		t.Errorf("LTC's time: %s", drawn)
	}
	m.startup.Editor.SetText("pass")
	handle()
	m.btnConfirm.Click()
	handle()
	waitFor(t, "no toast of the end", func() bool {
		msg, ok := l.Toast.Message()
		return ok && msg == values.StringF(values.StrWalletOpenAgain, "LTC")
	})

	m = newRepairModal(l, f, "LTC", func() {})
	m.OnAttachedToNavigator(new(modalWindow))
	m.startup.Editor.SetText("typed")
	m.btnCancel.Click()
	handle()
	if got := m.startup.Editor.Text(); got != "" {
		t.Errorf("closed with the password %q in the field", got)
	}
}

// TestRepairErrLine: each refusal has its own line, in Skarb's words.
func TestRepairErrLine(t *testing.T) {
	for err, want := range map[error]string{
		libwallet.ErrTradingWalletInUse:     "Another program is using the files of the LTC wallet",
		libwallet.ErrTradingRepairOrders:    "You have open orders with LTC",
		libwallet.ErrTradingRepairSpace:     "disk space",
		libwallet.ErrTradingWalletNotLoaded: "Restart Skarb to try again",
		libwallet.ErrTradingTurningOn:       orderErrLine(libwallet.ErrTradingTurningOn),
		libwallet.ErrTradingNotRunning:      orderErrLine(libwallet.ErrTradingNotRunning),
		errors.New("core's"):                values.String(values.StrRepairFailed),
	} {
		if line := repairErrLine("LTC", err); want == "" || !strings.Contains(line, want) {
			t.Errorf("%v: %q, want %q in it", err, line, want)
		}
	}
}

// TestSendNeedsCoins: a send refused for a swap that needs the coins says so.
func TestSendNeedsCoins(t *testing.T) {
	if got := errLine(fmt.Errorf("x: %w", libwallet.ErrTradingSwapUnsent)); !strings.Contains(got, "A swap of yours still needs these coins") {
		t.Errorf("%q", got)
	}
	if got := errLine(libwallet.ErrTradingSendOut); !strings.Contains(got, "Your last send is still under way") {
		t.Errorf("%q", got)
	}
}

// repairLines are what each state says of BTC, whether it has the button and
// whether the wallet is closed.
var repairLines = map[libwallet.WalletRepair]struct {
	line           string
	button, closed bool
}{
	libwallet.RepairNotOpened: {"did not open", true, true},
	libwallet.RepairStuck:     {"has stopped syncing. Restart Skarb first", true, false},
	libwallet.RepairRunning:   {"is being repaired", false, true},
	libwallet.RepairScanning:  {"was repaired and is syncing. This takes about 10 minutes", false, false},
	libwallet.RepairScanStuck: {"was repaired but has stopped syncing", false, false},
	libwallet.RepairRestart:   {"If it is not sent in a few minutes, restart Skarb", false, false},
}

// TestCoinPageRepair: each state's line and button; a closed wallet is not
// read, and its page has nothing else; the button opens the dialog.
func TestCoinPageRepair(t *testing.T) {
	for s, want := range repairLines {
		f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}}
		setRepair(&f.fakeRepair, "BTC", s)
		pg := testPage(t, f, values.StrInfo)
		win := new(modalWindow)
		pg.OnAttachedToNavigator(win)
		pg.tick = 0
		pg.refresh()
		drawn := strings.Join(drawnCoin(pg, values.StrInfo), " ")
		if !strings.Contains(drawn, want.line) || strings.Contains(drawn, "Repair wallet") != want.button {
			t.Errorf("state %d: want %q, button %v: %s", s, want.line, want.button, drawn)
		}
		if strings.Contains(drawn, "Spendable") == want.closed || (f.count(&f.reads) == 0) != want.closed {
			t.Errorf("state %d: the wallet read %d times, drawn: %s", s, f.reads, drawn)
		}
		for _, tab := range []string{values.StrSend, values.StrReceive} {
			if got := drawnCoin(pg, tab); want.closed && strings.Join(got, " ") != drawn {
				t.Errorf("state %d: with the wallet closed %s draws %q, want only %q", s, tab, got, drawn)
			}
		}
		pg.repair.button.Click()
		frame(pg)
		if len(win.shown) == 1 != want.button {
			t.Errorf("state %d: %d dialogs", s, len(win.shown))
		}
	}

	// Before the login is over the wallet is closed and nothing is wrong.
	f := &fakeCoins{running: true, walletErr: libwallet.ErrTradingWalletNotOpened}
	pg := testPage(t, f, values.StrInfo)
	pg.refresh()
	if pg.state.err != nil || !pg.state.running {
		t.Errorf("in a login: %+v", pg.state)
	}
}

func drawnCoin(pg *CoinPage, tab string) []string {
	pg.mu.Lock()
	st := pg.state
	pg.mu.Unlock()
	return drawnText(layoutFunc(func(gtx C) D { return pg.layoutBody(gtx, st, tab) }), 900)
}

type layoutFunc func(C) D

func (f layoutFunc) Layout(gtx C) D { return f(gtx) }

// TestOrdersPageRepair: each state's line and button are over the lists. The
// orders of a wallet that did not open say to repair it; an order read as on hold
// before the wallet opened says nothing.
func TestOrdersPageRepair(t *testing.T) {
	for s, want := range repairLines {
		open, past := myOrders()
		open[0].OnHold = "BTC"
		f := &fakeMyOrders{open: open, past: past}
		setRepair(&f.fakeRepair, "BTC", s)
		pg := ordersPage(t, f)
		win := new(modalWindow)
		pg.OnAttachedToNavigator(win)
		pg.refresh()
		drawn := strings.Join(drawnText(pg, 2000), " ")
		if button := strings.Contains(drawn, "Repair wallet"); !strings.Contains(drawn, want.line) || button != want.button {
			t.Errorf("state %d: want %q, button %v: %s", s, want.line, want.button, drawn)
		}
		lines := map[bool]int{true: 2}[s == libwallet.RepairNotOpened] // over the lists and at the order
		if strings.Contains(drawn, "Restart Skarb to try again") || strings.Count(drawn, "Repair it as soon as you can") != lines {
			t.Errorf("state %d, its order: %s", s, drawn)
		}
		pg.repairs["BTC"].button.Click()
		ordersFrame(pg)
		if len(win.shown) == 1 != want.button {
			t.Errorf("state %d: %d dialogs", s, len(win.shown))
		}
		pg.OnNavigatedFrom()
	}
}
