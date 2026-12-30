package trading

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"image"

	"gioui.org/f32"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/device"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/notification"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// fakeCoins is libwallet as the page sees it, for one coin.
type fakeCoins struct {
	fakeRepair
	mu        sync.Mutex
	running   bool
	wallet    *libwallet.CoinWallet
	walletErr error
	txs       []libwallet.CoinTx // newest first
	txReads   []string           // "n after before", per read
	fee       func(atoms uint64) (fee, rate uint64, err error)
	verifyErr error
	sendTxid  string
	sendErr   error
	sendGate  chan struct{} // a send waits on it, when set
	unclear   string        // the send to check
	unclearIn string        // its coin; "" for any
	noteErr   error         // its read's
	checkErr  error
	balance   chan struct{} // a wallet read waits on it, when set
	checked   []string
	nextErr   error
	feeAsks   []string // "atoms subtract", per estimate
	sends     []string // "address atoms subtract rate startup", per send
	coins     []string // "fee symbol address" or "send symbol address", per call
	nextAddrs int
	reads     int // wallet reads
}

func (f *fakeCoins) TradingRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *fakeCoins) TradingCoinWallet(string) (*libwallet.CoinWallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if gate := f.balance; gate != nil {
		f.mu.Unlock()
		<-gate
		f.mu.Lock()
	}
	return f.wallet, f.walletErr
}

func (f *fakeCoins) TradingCoinTxs(_ string, n int, before string) ([]libwallet.CoinTx, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.txReads = append(f.txReads, fmt.Sprintf("%d after %q", n, before))
	start := 0
	if before != "" {
		start = slices.IndexFunc(f.txs, func(tx libwallet.CoinTx) bool { return tx.ID == before }) + 1
	}
	return f.txs[start:min(start+n, len(f.txs))], nil
}

func (f *fakeCoins) TradingCoinNextAddress(string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextAddrs++
	return "", f.nextErr
}

// count reads one of the fake's counters under its lock.
func (f *fakeCoins) count(n *int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *n
}

// askCount is how many fees were asked for.
func (f *fakeCoins) askCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.feeAsks)
}

// sent is the sends made so far.
func (f *fakeCoins) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sends)
}

// waitFor polls cond for up to 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func (f *fakeCoins) TradingCoinSendFee(symbol, addr string, atoms uint64, subtract bool) (fee, rate uint64, err error) {
	f.mu.Lock()
	f.feeAsks = append(f.feeAsks, fmt.Sprintf("%d %v", atoms, subtract))
	f.coins = append(f.coins, "fee "+symbol+" "+addr)
	estimate := f.fee
	f.mu.Unlock()
	if estimate == nil {
		return 1, 5, nil
	}
	return estimate(atoms)
}

func (f *fakeCoins) TradingCoinSend(symbol, addr string, atoms uint64, subtract bool, rate uint64, startup string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, fmt.Sprintf("%s %d %v %d %s", addr, atoms, subtract, rate, startup))
	f.coins = append(f.coins, "send "+symbol+" "+addr)
	gate := f.sendGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	return f.sendTxid, f.sendErr
}

func (f *fakeCoins) TradingUnclearSend(symbol string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unclearIn != "" && f.unclearIn != symbol {
		return "", nil
	}
	if f.noteErr != nil {
		return "", f.noteErr
	}
	return f.unclear, nil
}

func (f *fakeCoins) TradingSendChecked(symbol, txID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.checkErr != nil {
		return f.checkErr
	}
	f.checked, f.unclear = append(f.checked, symbol+" "+txID), ""
	return nil
}

func (f *fakeCoins) VerifyStartupPassphrase(string) error { return f.verifyErr }

func testPage(t *testing.T, f *fakeCoins, tab string) *CoinPage { return testCoin(t, f, "BTC", tab) }

func testCoin(t *testing.T, f *fakeCoins, symbol, tab string) *CoinPage {
	t.Helper()
	th := cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)
	l := &load.Load{AppInfo: &load.AppInfo{}, Theme: th, Toast: notification.NewToast(th), Device: &device.Device{}}
	return newCoinPage(l, f, symbol, tab)
}

// frame runs the page's clicks and form, as a frame does.
func frame(pg *CoinPage) {
	pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)})
	if pg.tab == values.StrSend {
		drawSend(pg)
	}
}

// drawSend draws the Send tab.
func drawSend(pg *CoinPage) {
	pg.layoutSend(layout.Context{Ops: new(op.Ops), Constraints: layout.Exact(image.Pt(800, 600))})
}

// drawFee runs frames until the fee asked for has answered and is drawn.
func drawFee(t *testing.T, pg *CoinPage) {
	t.Helper()
	frame(pg)
	waitFor(t, "the fee asked for: no answer", func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return !pg.feeWait
	})
	frame(pg)
	drawSend(pg) // on another tab too
}

// errShown is the Send tab's error line.
func errShown(pg *CoinPage) string {
	_, line := pg.sendLines()
	return line
}

// settle waits for the page's send to finish, then runs a frame.
func settle(t *testing.T, pg *CoinPage) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		pg.mu.Lock()
		sending := pg.sending
		pg.mu.Unlock()
		if !sending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("send did not finish")
		}
	}
	frame(pg)
}

// fillSend fills the Send form and clicks Send at the fee drawn.
func fillSend(t *testing.T, pg *CoinPage, startup string) {
	t.Helper()
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	pg.startup.Editor.SetText(startup)
	drawFee(t, pg)
	pg.send.Click()
	frame(pg)
}

// TestCoinPageMax: Max fills the spendable balance, not the total, and ticks
// "Subtract fee": the fee must come out of all of it.
func TestCoinPageMax(t *testing.T) {
	f := &fakeCoins{running: true, sendTxid: "txid", wallet: &libwallet.CoinWallet{Available: 2_500_000, Immature: 3, Locked: 1_000_000, BondLocked: 7}}
	pg := testPage(t, f, values.StrSend)
	pg.refresh()
	pg.max.Click()
	frame(pg)
	if got := pg.amount.Editor.Text(); got != "0.025" {
		t.Errorf("Max: amount %q, want the spendable 0.025", got)
	}
	if !pg.subtract.Value {
		t.Error("Max: subtract fee not ticked")
	}
	pg.address.Editor.SetText("addr")
	pg.startup.Editor.SetText("pass")
	drawFee(t, pg)
	pg.send.Click()
	frame(pg)
	settle(t, pg)
	if want := []string{"addr 2500000 true 5 pass"}; !slices.Equal(f.sends, want) {
		t.Errorf("Max, then Send: sends %v, want %v", f.sends, want)
	}
}

// TestCoinPageSend: a wrong startup password stops the send and shows under
// its field; a send core refuses as too small shows under the amount and keeps
// the form; a send that goes out clears the form. The startup password is
// cleared after each send, on a tab switch and when the page is left.
func TestCoinPageSend(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, verifyErr: errors.New(utils.ErrInvalidPassphrase)}
	pg := testPage(t, f, values.StrSend)
	pg.refresh()

	fillSend(t, pg, "wrong")
	settle(t, pg)
	if len(f.sends) != 0 {
		t.Errorf("wrong startup password: sent %v", f.sends)
	}
	if !pg.startup.HasError() {
		t.Error("wrong startup password: no error under its field")
	}
	if got := pg.startup.Editor.Text(); got != "" {
		t.Errorf("wrong startup password: field kept %q", got)
	}
	pg.startup.Editor.SetText("p")
	frame(pg)
	if pg.startup.HasError() {
		t.Error("startup password edited: its error kept")
	}

	f.verifyErr, f.sendErr = nil, libwallet.ErrTradingAmountTooSmall
	fillSend(t, pg, "pass")
	settle(t, pg)
	if !pg.amount.HasError() {
		t.Error("too small: no error under the amount")
	}
	if pg.address.Editor.Text() != "addr" || pg.amount.Editor.Text() != "0.01" {
		t.Errorf("too small: form %q %q, want it kept", pg.address.Editor.Text(), pg.amount.Editor.Text())
	}
	if got := pg.startup.Editor.Text(); got != "" {
		t.Errorf("too small: startup field kept %q", got)
	}

	f.sendErr, f.sendTxid = nil, "txid"
	fillSend(t, pg, "pass")
	settle(t, pg)
	if want := []string{"addr 1000000 false 5 pass", "addr 1000000 false 5 pass"}; !slices.Equal(f.sends, want) {
		t.Errorf("sends %v, want %v", f.sends, want)
	}
	if a, m, s := pg.address.Editor.Text(), pg.amount.Editor.Text(), pg.startup.Editor.Text(); a != "" || m != "" || s != "" {
		t.Errorf("after the send: form %q %q %q, want it cleared", a, m, s)
	}

	pg.startup.Editor.SetText("pass")
	pg.SelectTab(values.StrInfo)
	if got := pg.startup.Editor.Text(); got != "" {
		t.Errorf("tab switch: startup field kept %q", got)
	}
	pg.SelectTab(values.StrSend)
	pg.startup.Editor.SetText("pass")
	frame(pg)
	if pg.lastStartup != "pass" {
		t.Fatalf("the form read %q", pg.lastStartup)
	}
	pg.OnNavigatedFrom()
	if got := pg.startup.Editor.Text() + pg.lastStartup; got != "" {
		t.Errorf("page left: startup password kept %q", got)
	}
}

// TestCoinPageUnclear: a send that may have gone out shows what to check in
// place of the form, on a page opened later too, until the user has checked it.
func TestCoinPageUnclear(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, sendErr: &libwallet.SendUnclearError{TxID: "tx1"}}
	pg := testPage(t, f, values.StrSend)
	pg.refresh()
	fillSend(t, pg, "pass")
	settle(t, pg)
	if got := pg.unclearSend(); got != "tx1" {
		t.Fatalf("after the send: %q to check, want tx1", got)
	}
	if got := errShown(pg); got != "" {
		t.Errorf("a line under the form too: %q", got)
	}
	if got := pg.address.Editor.Text() + pg.amount.Editor.Text() + pg.startup.Editor.Text(); got != "" {
		t.Errorf("form %q, want it cleared", got)
	}
	if msg, success := pg.Toast.Message(); msg != "Check before you send again" || success { // the user may have left the page
		t.Errorf("message %q, a success %v", msg, success)
	}
	drawSend(pg) // the form is gone, and its button
	pg.send.Click()
	frame(pg)
	if n := len(f.sent()); n != 1 {
		t.Errorf("%d sends, want 1", n)
	}

	f.mu.Lock()
	f.unclear = "tx1"
	f.mu.Unlock()
	later := testPage(t, f, values.StrInfo)
	later.refresh()
	if got := later.unclearSend(); got != "tx1" { // known before Send opens
		t.Errorf("a page opened later: %q to check", got)
	}
	later.tab = values.StrSend
	f.walletErr = errors.New("no balance")
	later.refresh()
	if got := later.unclearSend(); got != "tx1" {
		t.Errorf("the wallet not read: %q to check", got)
	}
	f.noteErr = errors.New("no notes")
	later.refresh()
	if got := later.unclearSend(); got != "tx1" {
		t.Errorf("nothing read: %q to check", got)
	}
	f.walletErr, f.noteErr = nil, nil
	later.checked.Click()
	frame(later)
	waitFor(t, "checked: libwallet not told", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.checked) == 1 })
	if f.checked[0] != "BTC tx1" {
		t.Errorf("checked %v", f.checked)
	}
	later.refresh()
	if got := later.unclearSend(); got != "" {
		t.Errorf("once checked: %q to check", got)
	}
}

// TestCoinPageUnclearShown: what the block says of LTC, its Copy and its button.
func TestCoinPageUnclearShown(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, unclear: "tx1", unclearIn: "LTC", checkErr: errors.New("no database")}
	other := testPage(t, f, values.StrSend)
	other.refresh()
	if got := other.unclearSend(); got != "" {
		t.Errorf("BTC, with LTC's send unclear: %q to check", got)
	}
	pg := testCoin(t, f, "LTC", values.StrSend)
	pg.refresh()
	shown := func() string { return strings.Join(drawnCoin(pg, values.StrSend), "\n") }
	for _, want := range []string{"Check before you send again", "Your LTC may already be on the way", "Transaction ID", "tx1", "Copy", "I have checked it"} {
		if got := shown(); !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if got := shown(); strings.Contains(got, "%!") || strings.Contains(got, "Destination Address") {
		t.Errorf("the block: %q", got)
	}

	router, copied := new(input.Router), ""
	draw := func() {
		var o op.Ops
		gtx := layout.Context{Ops: &o, Source: router.Source(), Constraints: layout.Exact(image.Pt(900, 1000))}
		pg.HandleUserInteractions(gtx)
		pg.layoutBody(gtx, pg.state, values.StrSend)
		router.Frame(&o)
	}
	draw()
	for y := float32(4); y < 1000 && copied == "" && len(f.checked) == 0; y += 8 { // down to Copy, over the button
		at := pointer.Event{Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(8, y)}
		press, release := at, at
		press.Kind, release.Kind = pointer.Press, pointer.Release
		router.Queue(press, release)
		draw()
		if _, got, ok := router.WriteClipboard(); ok {
			copied = string(got)
		}
	}
	if copied != "tx1" {
		t.Fatalf("Copy, clicked where it is drawn: clipboard %q, want the transaction's ID", copied)
	}

	pg.checked.Click()
	frame(pg)
	waitFor(t, "a check that failed: no message", func() bool { msg, _ := pg.Toast.Message(); return msg == "no database" })
	f.mu.Lock()
	f.checkErr, f.noteErr = nil, errors.New("no notes")
	f.mu.Unlock()
	pg.refresh()
	if pg.state.err == nil || pg.unclearSend() != "tx1" {
		t.Errorf("notes not read: error %v, %q to check", pg.state.err, pg.unclearSend())
	}
	f.mu.Lock()
	f.noteErr = nil
	f.mu.Unlock()

	pg.OnNavigatedTo()
	defer pg.OnNavigatedFrom()
	settledReads(t, f)
	begun := time.Now()
	pg.checked.Click()
	frame(pg)
	waitFor(t, "checked: the block stays", func() bool { return pg.unclearSend() == "" })
	if took := time.Since(begun); took > refreshTick/2 {
		t.Errorf("checked: the block goes after %v", took)
	}
	if got := shown(); !strings.Contains(got, "Destination Address") || !slices.Equal(f.checked, []string{"LTC tx1"}) {
		t.Errorf("checked %v: %q", f.checked, got)
	}
}

// TestCoinPageSendRefused: a send refused as another is under way, or as a swap
// needs the coins, says so on Send and keeps the form; so does Send opened while
// the sends to check cannot be read.
func TestCoinPageSendRefused(t *testing.T) {
	for err, want := range map[error]string{
		libwallet.ErrTradingSendOut:    "Your last send is still under way. Wait until it ends, then try again.",
		libwallet.ErrTradingSwapUnsent: "A swap of yours still needs these coins.",
	} {
		f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, sendErr: err}
		pg := testPage(t, f, values.StrSend)
		pg.refresh()
		fillSend(t, pg, "pass")
		settle(t, pg)
		if got := strings.Join(drawnCoin(pg, values.StrSend), "\n"); !strings.Contains(got, want) || !strings.Contains(got, "Destination Address") {
			t.Errorf("no %q over the form in %q", want, got)
		}
		if got := pg.address.Editor.Text() + pg.amount.Editor.Text(); got != "addr0.01" {
			t.Errorf("%v: the form has %q", err, got)
		}
		if msg, _ := pg.Toast.Message(); msg != "" {
			t.Errorf("%v: message %q", err, msg)
		}
	}
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, noteErr: errors.New("no notes")}
	pg := testPage(t, f, values.StrSend)
	pg.refresh()
	if got := drawnCoin(pg, values.StrSend); !slices.Contains(got, "no notes") {
		t.Errorf("the sends to check not read: %q", got)
	}
	pg = testPage(t, f, values.StrInfo)
	if pg.refresh(); pg.state.err != nil {
		t.Errorf("Info, which needs no notes: %v", pg.state.err)
	}
	f.walletErr = errors.New("no balance")
	if pg.refresh(); !errors.Is(pg.state.err, f.walletErr) {
		t.Errorf("Info, the wallet not read either: %v", pg.state.err)
	}
}

// TestCoinPageUnclearClick: Send clicked just as a read finds a send to check.
func TestCoinPageUnclearClick(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, sendTxid: "txid"}
	pg := testPage(t, f, values.StrSend)
	pg.refresh()
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	pg.startup.Editor.SetText("pass")
	drawFee(t, pg)
	f.mu.Lock()
	f.unclear = "tx1"
	f.mu.Unlock()
	pg.refresh()
	pg.send.Click()
	pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)})
	settle(t, pg)
	if n := len(f.sent()); n != 0 {
		t.Errorf("%d sends", n)
	}
}

// TestCoinPageUnclearSlow: a balance that core takes long to read neither holds the
// send to check back nor hides one that came meanwhile.
func TestCoinPageUnclearSlow(t *testing.T) {
	slow := func(f *fakeCoins, pg *CoinPage) (done func()) {
		f.balance = make(chan struct{})
		over := make(chan struct{})
		go func() { pg.refresh(); close(over) }()
		waitFor(t, "no balance read", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.reads > 0 })
		return func() { close(f.balance); <-over }
	}
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, unclear: "tx1"}
	pg := testPage(t, f, values.StrSend)
	done := slow(f, pg)
	if got := pg.unclearSend(); got != "tx1" {
		t.Errorf("opened on Send, the balance not read yet: %q to check", got)
	}
	done()

	f = &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}}
	pg = testPage(t, f, values.StrSend)
	done = slow(f, pg)
	pg.mu.Lock()
	pg.state.unclear = "tx2" // as the send's end does
	pg.mu.Unlock()
	done()
	if got := pg.unclearSend(); got != "tx2" {
		t.Errorf("a send that ended during the read: %q to check", got)
	}
}

// TestCoinPageFeeStale: an estimate for an earlier form does not replace the
// later one's.
func TestCoinPageFeeStale(t *testing.T) {
	release := make(chan struct{})
	f := &fakeCoins{running: true, fee: func(atoms uint64) (uint64, uint64, error) {
		if atoms == 100 {
			<-release
			return 7, 1, nil
		}
		return 9, 1, nil
	}}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.000001")
	frame(pg)
	pg.amount.Editor.SetText("0.000002")
	frame(pg)
	fee := func() string { return feeLine(pg) }
	for deadline := time.Now().Add(5 * time.Second); fee() != "0.00000009 BTC"; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("fee %q, want the later form's", fee())
		}
	}
	close(release)
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if got := fee(); got != "0.00000009 BTC" {
			t.Fatalf("fee %q after the earlier estimate, want the later form's", got)
		}
	}
}

// feeLine is the fee the Send tab shows.
func feeLine(pg *CoinPage) string {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if q := pg.shownFee(); q != nil {
		return q.line
	}
	return ""
}

// TestCoinPageSendRate: a send pays the rate of the fee shown, a rate of 0
// (the wallet's fallback) too, though the rate has moved since.
func TestCoinPageSendRate(t *testing.T) {
	for _, shown := range []uint64{0, 7} {
		var rate atomic.Uint64
		rate.Store(shown)
		f := &fakeCoins{running: true, sendTxid: "txid", fee: func(uint64) (uint64, uint64, error) { return 9, rate.Load(), nil }}
		pg := testPage(t, f, values.StrSend)
		pg.address.Editor.SetText("addr")
		pg.amount.Editor.SetText("0.01")
		pg.startup.Editor.SetText("pass")
		drawFee(t, pg)
		rate.Store(1000)
		pg.send.Click()
		frame(pg)
		settle(t, pg)
		if want := []string{fmt.Sprintf("addr 1000000 false %d pass", shown)}; !slices.Equal(f.sent(), want) {
			t.Errorf("rate %d shown, 1000 now: sends %q, want %q", shown, f.sent(), want)
		}
	}
}

// TestCoinPageLTC: the LTC page asks for the fee and sends in LTC, to the
// address of the form, and names LTC in the fee line.
func TestCoinPageLTC(t *testing.T) {
	f := &fakeCoins{running: true, sendTxid: "txid"}
	pg := testCoin(t, f, "LTC", values.StrSend)
	fillSend(t, pg, "pass")
	fee, _ := pg.sendLines()
	settle(t, pg)
	f.mu.Lock()
	defer f.mu.Unlock()
	if want := []string{"fee LTC addr", "send LTC addr"}; !slices.Equal(f.coins, want) || fee != "0.00000001 LTC" {
		t.Errorf("calls %q, fee line %q; want %q, 0.00000001 LTC", f.coins, fee, want)
	}
}

// TestCoinPageOneSend: clicks on the disabled Send until the form clears send
// nothing more, however the send's end falls between a frame's steps.
func TestCoinPageOneSend(t *testing.T) {
	f := &fakeCoins{running: true, sendTxid: "txid"}
	pg := testPage(t, f, values.StrSend)
	for i := range 100 {
		fillSend(t, pg, "pass")
		for deadline := time.Now().Add(5 * time.Second); pg.address.Editor.Text() != ""; {
			if time.Now().After(deadline) {
				t.Fatalf("form %d: not cleared", i+1)
			}
			pg.send.Click()
			pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)})
		}
		settle(t, pg)
		if n := len(f.sent()); n != i+1 {
			t.Fatalf("form %d: %d sends, want one per form", i+1, n)
		}
	}
}

// TestCoinPageGreyClick: a click on Send as drawn disabled, handled after the
// send failed, starts no second one and keeps its error.
func TestCoinPageGreyClick(t *testing.T) {
	f := &fakeCoins{running: true, sendErr: errors.New("refused"), sendGate: make(chan struct{})}
	pg := testPage(t, f, values.StrSend)
	fillSend(t, pg, "pass")
	close(f.sendGate)
	waitFor(t, "send did not finish", func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return !pg.sending
	})
	pg.send.Click()
	frame(pg)
	settle(t, pg)
	if got := errShown(pg); len(f.sent()) != 1 || got != "refused" {
		t.Errorf("sends %q, error line %q; want one, refused", f.sent(), got)
	}
	f.sendErr, f.sendTxid = nil, "txid"
	fillSend(t, pg, "pass")
	settle(t, pg)
	if got := errShown(pg); len(f.sent()) != 2 || got != "" {
		t.Errorf("sent again: sends %q, error line %q; want two, none", f.sent(), got)
	}
}

// TestCoinPageEmptySend: the Send tab draws with nothing in the form.
func TestCoinPageEmptySend(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("empty form: panic: %v", r)
		}
	}()
	pg := testPage(t, &fakeCoins{running: true}, values.StrSend)
	if fee, line := pg.sendLines(); fee != "" || line != "" {
		t.Errorf("empty form: fee %q, error line %q; want none", fee, line)
	}
}

// TestYounger: a fee is a minute's; the computer's sleep counts, though Go's
// monotonic clock stands still in it.
func TestYounger(t *testing.T) {
	now := time.Now()
	if !younger(now.Add(-59*time.Second), feeAge) || younger(now.Add(-61*time.Second), feeAge) {
		t.Errorf("feeAge %v, want a minute", feeAge)
	}
	// An hour back by the wall clock alone: time.Time's first field holds its
	// seconds from bit 30.
	slept := time.Now()
	*(*uint64)(unsafe.Pointer(&slept)) -= 3600 << 30
	if d := time.Since(slept); d > time.Minute || time.Now().Round(0).Sub(slept.Round(0)) < time.Hour {
		t.Fatal("time.Time's layout changed: this test needs another way to age its wall clock")
	}
	if younger(slept, feeAge) {
		t.Error("an hour's sleep: the fee still counts as a new one")
	}
}

// TestCoinPageNoFeeShown: a send goes out only at a fee on the screen. While
// the fee is asked for, Send is disabled; after it failed, a click asks again
// and shows the error; the click after the fee is drawn sends, at its rate.
func TestCoinPageNoFeeShown(t *testing.T) {
	form := func(f *fakeCoins) *CoinPage {
		pg := testPage(t, f, values.StrSend)
		pg.address.Editor.SetText("addr")
		pg.amount.Editor.SetText("0.01")
		pg.startup.Editor.SetText("pass")
		frame(pg)
		return pg
	}
	click := func(pg *CoinPage) {
		pg.send.Click()
		frame(pg)
		settle(t, pg)
	}
	setFee := func(f *fakeCoins, fee func(uint64) (uint64, uint64, error)) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fee = fee
	}

	release := make(chan struct{})
	f := &fakeCoins{running: true, sendTxid: "txid", fee: func(uint64) (uint64, uint64, error) { <-release; return 9, 7, nil }}
	pg := form(f)
	if pg.send.Enabled() {
		t.Error("fee asked for: Send enabled")
	}
	click(pg) // the button widget takes a click while disabled
	close(release)
	drawFee(t, pg)
	if n := f.askCount(); n != 1 || len(f.sent()) != 0 {
		t.Errorf("clicked while the fee is asked for: %d estimates, sends %q; want 1, none", n, f.sent())
	}
	if !pg.send.Enabled() || pg.startup.Editor.Text() != "pass" {
		t.Errorf("fee shown: Send enabled %v, startup password %q; want true, kept", pg.send.Enabled(), pg.startup.Editor.Text())
	}
	// The form changes in the frame that handles the click.
	setFee(f, func(uint64) (uint64, uint64, error) { return 9, 8, nil })
	pg.amount.Editor.SetText("0.02")
	click(pg)
	drawFee(t, pg)
	if len(f.sent()) != 0 {
		t.Errorf("clicked as the form changed: sends %q, want none", f.sent())
	}
	click(pg)
	if want := []string{"addr 2000000 false 8 pass"}; !slices.Equal(f.sent(), want) {
		t.Errorf("clicked at the fee shown: sends %q, want %q", f.sent(), want)
	}

	// An earlier form's answer does not end the wait for the later one's.
	first, second := make(chan struct{}), make(chan struct{})
	f = &fakeCoins{running: true, fee: func(atoms uint64) (uint64, uint64, error) {
		if atoms == 1000000 {
			<-first
			return 1, 1, nil
		}
		<-second
		return 2, 2, nil
	}}
	pg = form(f)
	pg.amount.Editor.SetText("0.02")
	frame(pg)
	waitFor(t, "two estimates not asked for", func() bool { return f.askCount() == 2 })
	close(first)
	time.Sleep(50 * time.Millisecond) // its answer comes off the frame
	frame(pg)
	if pg.send.Enabled() {
		t.Error("an earlier form's fee answered: Send enabled")
	}
	close(second)
	drawFee(t, pg)

	f = &fakeCoins{running: true, sendTxid: "txid", fee: func(uint64) (uint64, uint64, error) { return 0, 0, errors.New("no rate") }}
	pg = form(f)
	drawFee(t, pg)
	if got := errShown(pg); got != "" || !pg.send.Enabled() {
		t.Errorf("estimate failed: error line %q, Send enabled %v; want none before a click, true", got, pg.send.Enabled())
	}
	click(pg)
	drawFee(t, pg)
	if n, got := f.askCount(), errShown(pg); n != 2 || got != "no rate" || len(f.sent()) != 0 {
		t.Errorf("clicked after a failed estimate: %d estimates, error line %q, sends %q; want 2, its error, none", n, got, f.sent())
	}
	// A minute goes by from the failure, not from the asking, before the page
	// asks by itself: a slow failure would keep Send disabled.
	pg.feeAsked = time.Now().Add(-feeAge)
	setFee(f, func(uint64) (uint64, uint64, error) {
		pg.mu.Lock()
		pg.feeAsked = time.Now().Add(-feeAge) // the estimate took a minute
		pg.mu.Unlock()
		return 0, 0, errors.New("no rate")
	})
	drawFee(t, pg)
	frame(pg)
	if n := f.askCount(); n != 3 || !pg.send.Enabled() {
		t.Errorf("a slow estimate failed: %d estimates, Send enabled %v; want 3, true", n, pg.send.Enabled())
	}
	// The last send's error stays until a click asks again, then gives way,
	// also in the frame in which the page asks by itself.
	for _, ago := range []time.Duration{0, feeAge} {
		pg.mu.Lock()
		pg.sendErr, pg.feeAsked = "refused", time.Now().Add(-ago)
		pg.mu.Unlock()
		if got := errShown(pg); got != "refused" {
			t.Errorf("a send refused before: error line %q, want refused", got)
		}
		n := f.askCount()
		click(pg)
		drawFee(t, pg)
		if got := f.askCount(); got != n+1 {
			t.Errorf("clicked, the fee asked for %v ago: asked for %d times more, want once", ago, got-n)
		}
		if got := errShown(pg); got != "no rate" {
			t.Errorf("clicked, the fee asked for %v ago, the estimate failing: error line %q, want its error", ago, got)
		}
	}
	// An error with a field takes the line's place.
	setFee(f, func(uint64) (uint64, uint64, error) { return 0, 0, libwallet.ErrTradingInsufficientFunds })
	click(pg)
	drawFee(t, pg)
	if got := errShown(pg); got != "" || !pg.amount.HasError() {
		t.Errorf("funds short after another error: error line %q, under the amount %v; want none, true", got, pg.amount.HasError())
	}
	setFee(f, func(uint64) (uint64, uint64, error) { return 9, 6, nil })
	click(pg)
	drawFee(t, pg)
	if got := errShown(pg); got != "" || len(f.sent()) != 0 {
		t.Errorf("clicked again, the fee there now: error line %q, sends %q; want none, none", got, f.sent())
	}
	click(pg)
	if want := []string{"addr 1000000 false 6 pass"}; !slices.Equal(f.sent(), want) {
		t.Errorf("clicked at the fee shown after a failure: sends %q, want %q", f.sent(), want)
	}

	// Clicked while the fee is asked for, Send disabled: nothing changes.
	for _, refused := range []string{"", "refused"} {
		release := make(chan struct{})
		setFee(f, func(uint64) (uint64, uint64, error) { <-release; return 0, 0, errors.New("no rate") })
		pg = form(f)
		pg.mu.Lock()
		pg.sendErr = refused
		pg.mu.Unlock()
		click(pg)
		close(release)
		drawFee(t, pg)
		if got := errShown(pg); got != refused {
			t.Errorf("clicked while asked for: error line %q, want %q as before", got, refused)
		}
	}

	// A fee that came since: a later failure waits for a click of its own.
	setFee(f, func(uint64) (uint64, uint64, error) { return 0, 0, errors.New("no rate") })
	pg = form(f)
	drawFee(t, pg)
	click(pg)
	drawFee(t, pg)
	for _, fail := range []bool{false, true} {
		setFee(f, func(uint64) (uint64, uint64, error) {
			if fail {
				return 0, 0, errors.New("no rate")
			}
			return 9, 6, nil
		})
		pg.mu.Lock()
		pg.feeAsked = time.Now().Add(-feeAge)
		pg.mu.Unlock()
		drawFee(t, pg)
		if got := errShown(pg); got != "" {
			t.Errorf("clicked before the fee came, a refresh failing %v: error line %q, want none", fail, got)
		}
	}

	// Changing the form takes the failed estimate's error away.
	pg = form(f)
	drawFee(t, pg)
	click(pg)
	drawFee(t, pg)
	pg.amount.Editor.SetText("0.03")
	drawFee(t, pg)
	if got := errShown(pg); got != "" {
		t.Errorf("form changed after a failed estimate: error line %q, want none", got)
	}
}

// TestCoinPageFeeRefresh: a fee shown for a minute is asked for again and
// stays until the answer; one twice as old, as after the computer slept, or
// from before the clock was set back, is neither shown nor paid.
func TestCoinPageFeeRefresh(t *testing.T) {
	release := make(chan struct{})
	f := &fakeCoins{running: true, sendTxid: "txid", fee: func(uint64) (uint64, uint64, error) { return 1, 1, nil }}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	const first, second = "0.00000001 BTC", "0.00000002 BTC"
	waitFor(t, "no fee shown", func() bool { return feeLine(pg) == first })
	f.mu.Lock()
	f.fee = func(uint64) (uint64, uint64, error) { <-release; return 2, 2, nil }
	f.mu.Unlock()
	age := func(d time.Duration) {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		pg.feeAsked = time.Now().Add(-d)
		pg.quote.at = pg.feeAsked
	}

	age(feeAge - 5*time.Second)
	frame(pg)
	time.Sleep(50 * time.Millisecond) // an estimate runs off the frame
	if n := f.askCount(); n != 1 {
		t.Fatalf("a fee under a minute old: asked for %d times, want 1", n)
	}
	age(feeAge)
	frame(pg)
	waitFor(t, "a fee a minute old: not asked for again", func() bool { return f.askCount() == 2 })
	if got := feeLine(pg); got != first {
		t.Errorf("fee asked for again: %q shown until the answer, want %q", got, first)
	}
	if !pg.send.Enabled() {
		t.Error("fee asked for again, the last one shown: Send disabled")
	}
	// A slow answer: asked for again meanwhile, it would never be the last.
	age(feeAge)
	frame(pg)
	time.Sleep(50 * time.Millisecond)
	if n := f.askCount(); n != 2 {
		t.Errorf("a minute into the second estimate: asked for %d times, want 2", n)
	}
	answered := time.Now()
	close(release)
	waitFor(t, "the second estimate not shown", func() bool { return feeLine(pg) == second })
	pg.mu.Lock()
	if !pg.quote.at.Before(answered) {
		t.Error("a fee's age counts from its answer, want from when it was asked for")
	}
	pg.mu.Unlock()

	for _, c := range []struct {
		name string
		age  time.Duration
	}{{"two minutes old", 2 * feeAge}, {"from before the clock was set back", -time.Hour}} {
		age(c.age)
		if got := feeLine(pg); got != "" {
			t.Errorf("a fee %s: %q shown, want none", c.name, got)
		}
		if got, _ := pg.sendLines(); got != "" {
			t.Errorf("a fee %s: %q drawn, want none", c.name, got)
		}
		n := f.askCount()
		frame(pg)
		waitFor(t, "a fee "+c.name+": not asked for again", func() bool { return f.askCount() == n+1 })
		waitFor(t, "a fee "+c.name+": no new one shown", func() bool { return feeLine(pg) == second })
	}

	// Nor paid: a click sends nothing until the new fee is drawn.
	for i, d := range []time.Duration{2 * feeAge, -time.Hour} {
		pg.address.Editor.SetText("addr")
		pg.amount.Editor.SetText("0.01")
		pg.startup.Editor.SetText("pass")
		drawFee(t, pg)
		wait := make(chan struct{})
		f.mu.Lock()
		f.fee = func(uint64) (uint64, uint64, error) { <-wait; return 9, 9, nil }
		f.mu.Unlock()
		age(d)
		frame(pg)
		if pg.send.Enabled() {
			t.Errorf("a fee aged %v, asked for again: Send enabled", d)
		}
		pg.send.Click()
		frame(pg)
		settle(t, pg)
		close(wait)
		drawFee(t, pg)
		if got := f.sent(); len(got) != i {
			t.Errorf("a fee aged %v clicked: sends %q, want no new one", d, got)
		}
		pg.send.Click()
		frame(pg)
		settle(t, pg)
		if got := f.sent(); len(got) != i+1 || got[i] != "addr 1000000 false 9 pass" {
			t.Errorf("the fee asked for again clicked: sends %q, want one more, at 9", got)
		}
	}

	// A refresh that fails takes the fee away.
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	drawFee(t, pg)
	f.mu.Lock()
	f.fee = func(uint64) (uint64, uint64, error) { return 0, 0, errors.New("no rate") }
	f.mu.Unlock()
	age(feeAge)
	drawFee(t, pg)
	if got := feeLine(pg); got != "" {
		t.Errorf("the refresh failed: %q shown, want none", got)
	}
}

// TestCoinPageDrawnFee: a click made on a fee that was replaced, or got too
// old, before the frame that handles it sends nothing; the next click, made on
// the fee drawn then, does. A new estimate of the same fee does not stop it.
func TestCoinPageDrawnFee(t *testing.T) {
	for _, c := range []struct {
		name  string
		now   feeQuote
		age   time.Duration
		sends []string
	}{
		{"same fee", feeQuote{line: "fee", rate: 7}, 0, []string{"addr 1000000 false 7 pass"}},
		{"another fee", feeQuote{line: "more", rate: 7}, 0, nil},
		{"another rate", feeQuote{line: "fee", rate: 8}, 0, nil},
		{"too old", feeQuote{line: "fee", rate: 7}, 2 * feeAge, nil},
		{"none drawn", feeQuote{line: "fee", rate: 7}, 0, nil},
	} {
		// The form's own estimate does not answer: the test sets the fees.
		wait := make(chan struct{})
		f := &fakeCoins{running: true, sendTxid: "txid", fee: func(uint64) (uint64, uint64, error) { <-wait; return 0, 0, errors.New("late") }}
		pg := testPage(t, f, values.StrSend)
		pg.address.Editor.SetText("addr")
		pg.amount.Editor.SetText("0.01")
		pg.startup.Editor.SetText("pass")
		frame(pg)
		set := func(q feeQuote, age time.Duration) {
			q.at = time.Now().Add(-age)
			pg.mu.Lock()
			pg.quote = &q
			pg.mu.Unlock()
		}
		if c.name != "none drawn" {
			set(feeQuote{line: "fee", rate: 7}, 0)
		} else { // Send is enabled with no fee once an estimate has failed
			pg.mu.Lock()
			pg.feeWait = false
			pg.mu.Unlock()
		}
		frame(pg)
		if !pg.send.Enabled() {
			t.Fatalf("%s: Send disabled before the click", c.name)
		}
		set(c.now, c.age)
		pg.send.Click()
		frame(pg)
		settle(t, pg)
		if got := f.sent(); !slices.Equal(got, c.sends) {
			t.Errorf("%s: sends %q, want %q", c.name, got, c.sends)
		}
		if c.sends == nil {
			set(c.now, 0)
			frame(pg)
			pg.send.Click()
			frame(pg)
			settle(t, pg)
			if got, want := f.sent(), []string{fmt.Sprintf("addr 1000000 false %d pass", c.now.rate)}; !slices.Equal(got, want) {
				t.Errorf("%s, clicked again on it: sends %q, want %q", c.name, got, want)
			}
		}
		close(wait)
	}
}

// TestCoinPageNoRefreshSending: a fee that turns a minute old during a send is
// asked for again only after it: the coins the send took would read as funds
// short.
func TestCoinPageNoRefreshSending(t *testing.T) {
	f := &fakeCoins{running: true, sendErr: errors.New("refused"), sendGate: make(chan struct{})}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	pg.startup.Editor.SetText("pass")
	drawFee(t, pg)
	pg.send.Click()
	frame(pg)
	waitFor(t, "nothing sent", func() bool { return len(f.sent()) == 1 })
	pg.feeAsked = time.Now().Add(-feeAge)
	frame(pg)
	time.Sleep(50 * time.Millisecond) // an estimate runs off the frame
	if n := f.askCount(); n != 1 {
		t.Errorf("a fee a minute old during a send: asked for %d times, want 1", n)
	}
	close(f.sendGate)
	settle(t, pg)
	waitFor(t, "after the send: not asked for again", func() bool { return f.askCount() == 2 })
}

// TestCoinPageRefreshClearsErr: funds short, then a deposit: the refreshed fee
// takes the error under the amount away.
func TestCoinPageRefreshClearsErr(t *testing.T) {
	f := &fakeCoins{running: true, fee: func(uint64) (uint64, uint64, error) { return 0, 0, libwallet.ErrTradingInsufficientFunds }}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	waitFor(t, "funds short: no error under the amount", func() bool { frame(pg); return pg.amount.HasError() })
	if got := feeLine(pg); got != "" {
		t.Errorf("funds short: fee %q shown", got)
	}
	refresh := func(fee func(uint64) (uint64, uint64, error)) {
		f.mu.Lock()
		f.fee = fee
		f.mu.Unlock()
		pg.feeAsked = time.Now().Add(-feeAge)
		drawFee(t, pg)
	}
	refresh(func(uint64) (uint64, uint64, error) { return 0, 0, errors.New("no rate") })
	if !pg.amount.HasError() {
		t.Error("a refresh failing for another reason: the funds error gone")
	}
	refresh(nil)
	if feeLine(pg) == "" || pg.amount.HasError() {
		t.Errorf("funds there: fee %q, the error kept %v; want a fee, false", feeLine(pg), pg.amount.HasError())
	}

	// Once only: a send's refusal after it stays, one set in the same frame too.
	f.sendErr = libwallet.ErrTradingInsufficientFunds
	fillSend(t, pg, "pass")
	settle(t, pg)
	frame(pg)
	frame(pg)
	if !pg.amount.HasError() {
		t.Error("a send refused after the refresh: its error gone")
	}
	pg.amount.SetError("")
	pg.mu.Lock()
	pg.clearErrs, pg.amountErr = true, "refused"
	pg.mu.Unlock()
	frame(pg)
	if !pg.amount.HasError() {
		t.Error("a send refused as a refresh answers: its error gone")
	}
}

// TestCoinPageReads: Transactions reads one more than a page to tell whether
// a next page exists, pages back and forth, and opens on its first page; a
// read that finds trading stopped says so; Info's rows and the list's labels.
func TestCoinPageReads(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}
	for i := range txsPerPage + 1 {
		f.txs = append(f.txs, libwallet.CoinTx{ID: fmt.Sprint(i)})
	}
	pg := testPage(t, f, values.StrTransactions)
	pg.refresh()
	if !pg.state.more || len(pg.state.txs) != txsPerPage || f.txReads[0] != fmt.Sprintf("%d after \"\"", txsPerPage+1) {
		t.Errorf("first page of %d: more %v, %d shown, read %v", len(f.txs), pg.state.more, len(pg.state.txs), f.txReads)
	}
	pg.prevPage.Click()
	frame(pg)
	if len(pg.pages) != 1 {
		t.Fatalf("back from the first page: pages %q", pg.pages)
	}
	pg.nextPage.Click()
	frame(pg)
	pg.nextPage.Click() // before the next page is read: waits for it
	frame(pg)
	if want := []string{"", fmt.Sprint(txsPerPage - 1)}; !slices.Equal(pg.pages, want) {
		t.Errorf("two clicks before a read: pages %q, want %q", pg.pages, want)
	}
	pg.refresh()
	if want := []string{"", fmt.Sprint(txsPerPage - 1)}; !slices.Equal(pg.pages, want) || pg.state.more || len(pg.state.txs) != 1 {
		t.Errorf("next page: pages %q, more %v, %d shown; want %q, no more, 1", pg.pages, pg.state.more, len(pg.state.txs), want)
	}
	pg.prevPage.Click()
	frame(pg)
	if !slices.Equal(pg.pages, []string{""}) {
		t.Errorf("back from the second page: pages %q, want the first", pg.pages)
	}
	pg.refresh()
	pg.nextPage.Click()
	frame(pg)
	pg.SelectTab(values.StrTransactions)
	if !slices.Equal(pg.pages, []string{""}) {
		t.Errorf("tab opened again: pages %q, want the first", pg.pages)
	}

	f.txs = f.txs[:txsPerPage]
	pg.refresh()
	if pg.state.more {
		t.Errorf("exactly a page: more")
	}

	f.walletErr = errors.New("wallet read failed")
	pg.refresh()
	if !pg.state.running || pg.state.err == nil {
		t.Errorf("a read failing: running %v, error %v; want running, the error", pg.state.running, pg.state.err)
	}
	f.walletErr = libwallet.ErrTradingNotRunning
	pg.refresh()
	if pg.state.running {
		t.Error("trading stopped: page still running")
	}

	info := testPage(t, f, values.StrInfo)
	info.viewAll.Click()
	frame(info)
	if got := info.SelectedTab(); got != values.StrTransactions {
		t.Errorf("View All: tab %q, want Transactions", got)
	}

	w := &libwallet.CoinWallet{Available: 1, Immature: 2, OrderLocked: 3, ContractLocked: 4, BondLocked: 5, BondReserves: 6, Locked: 9}
	want := []balanceRow{{values.StrTotalBalance, w.Total()}, {values.StrLabelSpendable, 1}, {values.StrImmature, 2}, {values.StrLockedInOrders, 3},
		{values.StrInSwapContracts, 4}, {values.StrInBonds, 5}, {values.StrReservedForBondRenewal, 6}}
	if got := balanceRows(w); !slices.Equal(got, want) {
		t.Errorf("Info rows %v, want %v", got, want)
	}
	if txKind(libwallet.CoinTx{Received: true}) != values.String(values.StrReceived) || txKind(libwallet.CoinTx{}) != values.String(values.StrSent) {
		t.Error("Received and Sent labels swapped")
	}
}

// TestCoinPageReceive: Copy copies the address the page shows, Next address
// asks the wallet for a new one.
func TestCoinPageReceive(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Address: "bcrt1qshown"}}
	pg := testPage(t, f, values.StrReceive)
	pg.refresh()
	router := new(input.Router)
	pg.copyAddr.Click()
	pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops), Source: router.Source()})
	if _, got, ok := router.WriteClipboard(); !ok || string(got) != "bcrt1qshown" {
		t.Errorf("Copy: clipboard %q, %v; want the shown address", got, ok)
	}
	if msg, ok := pg.Toast.Message(); msg != values.String(values.StrCopied) || !ok {
		t.Errorf("Copy: message %q, %v; want %q", msg, ok, values.String(values.StrCopied))
	}

	// With no address shown yet, Copy copies nothing and says nothing.
	empty := testPage(t, &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}, values.StrReceive)
	empty.refresh()
	router = new(input.Router)
	empty.copyAddr.Click()
	empty.HandleUserInteractions(layout.Context{Ops: new(op.Ops), Source: router.Source()})
	if _, got, ok := router.WriteClipboard(); ok {
		t.Errorf("Copy with no address: clipboard %q", got)
	}
	if msg, _ := empty.Toast.Message(); msg != "" {
		t.Errorf("Copy with no address: message %q", msg)
	}
	pg.nextAddr.Click()
	frame(pg)
	waitFor(t, "Next address: no new address asked for", func() bool { return f.count(&f.nextAddrs) > 0 })
	time.Sleep(50 * time.Millisecond)
	if got := f.count(&f.nextAddrs); got != 1 {
		t.Errorf("Next address: %d new addresses asked for, want 1", got)
	}
}

// TestCoinPageReadLoop: the page reads core while it shows and stops when
// left.
func TestCoinPageReadLoop(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}
	pg := testPage(t, f, values.StrInfo)
	pg.OnNavigatedTo()
	waitFor(t, "shown: no read", func() bool { return f.count(&f.reads) > 0 })
	pg.OnNavigatedFrom()
	if pg.cancel != nil {
		t.Fatal("left: read loop kept")
	}
	// A read under way when left ends: wait for the count to settle.
	n := f.count(&f.reads)
	for settled := 0; settled < 3; time.Sleep(20 * time.Millisecond) {
		if m := f.count(&f.reads); m == n {
			settled++
		} else {
			n, settled = m, 0
		}
	}
	pg.refreshSoon()
	time.Sleep(100 * time.Millisecond)
	if got := f.count(&f.reads); got != n {
		t.Errorf("left: %d reads after, want none", got-n)
	}
	pg.OnNavigatedTo()
	waitFor(t, "shown again: no read", func() bool { return f.count(&f.reads) > n })
	pg.OnNavigatedFrom()

	// Each frame starts the loop: only the first does.
	var runs atomic.Int32
	l := newReadLoop()
	l.start(func() { runs.Add(1) })
	l.start(func() { runs.Add(1) })
	waitFor(t, "started: no read", func() bool { return runs.Load() > 0 })
	time.Sleep(100 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Errorf("started twice: %d loops", got)
	}
	l.stop()
	// Home passes a page shown over it on to this one's OnNavigatedFrom, not
	// its return: drawing the page starts the reads again.
	n = f.count(&f.reads)
	gtx := layout.Context{Ops: new(op.Ops), Constraints: layout.Exact(image.Pt(800, 600))}
	pg.Layout(gtx)
	waitFor(t, "drawn again: no read", func() bool { return f.count(&f.reads) > n })
	pg.OnNavigatedFrom()
}

// TestCoinPageErrors: an address the wallet does not take shows under the
// address field, from the estimate or the send; any other send error shows
// as the form's error line.
func TestCoinPageErrors(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, fee: func(uint64) (uint64, uint64, error) { return 0, 0, errors.New(utils.ErrInvalidAddress) }}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("not an address")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	waitFor(t, "estimate: no error under the address", func() bool { frame(pg); return pg.address.HasError() })
	pg.amount.SetError("x")
	pg.address.Editor.SetText("another")
	frame(pg)
	if pg.address.HasError() || pg.amount.HasError() {
		t.Error("form changed: field errors kept")
	}
	// An estimate that failed right before the form changes is of the old form.
	pg.mu.Lock()
	pg.amountErr, pg.addrErr = "old", "old"
	pg.mu.Unlock()
	pg.address.Editor.SetText("a third")
	frame(pg)
	if pg.amount.HasError() || pg.address.HasError() {
		t.Error("form changed: the old form's errors show")
	}

	f.mu.Lock()
	f.fee = func(uint64) (uint64, uint64, error) { return 0, 0, libwallet.ErrTradingInsufficientFunds }
	f.mu.Unlock()
	pg.amount.Editor.SetText("2")
	frame(pg)
	waitFor(t, "estimate short of funds: no error under the amount", func() bool { frame(pg); return pg.amount.HasError() })

	f.mu.Lock()
	f.fee = nil
	f.mu.Unlock()
	for _, c := range []struct {
		name               string
		err                error
		addr, amount, line bool
	}{
		{"send of a bad address", errors.New(utils.ErrInvalidAddress), true, false, false},
		{"send short of funds", libwallet.ErrTradingInsufficientFunds, false, true, false},
		{"send failing", errors.New("insufficient funds"), false, false, true},
	} {
		f.mu.Lock()
		f.sendErr = c.err
		f.mu.Unlock()
		pg.address.SetError("")
		pg.amount.SetError("")
		fillSend(t, pg, "pass")
		settle(t, pg)
		pg.mu.Lock()
		line := pg.sendErr != ""
		pg.mu.Unlock()
		if pg.address.HasError() != c.addr || pg.amount.HasError() != c.amount || line != c.line {
			t.Errorf("%s: under the address %v, under the amount %v, error line %v; want %v, %v, %v", c.name, pg.address.HasError(), pg.amount.HasError(), line, c.addr, c.amount, c.line)
		}
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{libwallet.ErrTradingAmountTooSmall, values.String(values.StrInvalidAmount)},
		{libwallet.ErrTradingInsufficientFunds, values.String(values.StrInsufficientFund)},
	} {
		pg.mu.Lock()
		pg.amountErr = ""
		pg.setFieldErr(c.err)
		got := pg.amountErr
		pg.mu.Unlock()
		if got != c.want {
			t.Errorf("%v: under the amount %q, want %q", c.err, got, c.want)
		}
	}
}

// TestCoinPageRows: a transaction row shows its kind, its amount, and its date
// or Pending; the pager's arrows show back past the first page and forward
// while a next page exists.
func TestCoinPageRows(t *testing.T) {
	at := time.Date(2026, 12, 14, 10, 30, 0, 0, time.Local)
	for _, c := range []struct {
		tx                 libwallet.CoinTx
		kind, amount, when string
	}{
		{libwallet.CoinTx{Received: true, Atoms: 2_500_000, Time: at}, values.String(values.StrReceived), "0.025 BTC", "2026-12-14 10:30"},
		{libwallet.CoinTx{Atoms: 1}, values.String(values.StrSent), "0.00000001 BTC", values.String(values.StrPending)},
	} {
		if kind, amount, when := txRow(c.tx, "BTC"); kind != c.kind || amount != c.amount || when != c.when {
			t.Errorf("row %+v: %q %q %q, want %q %q %q", c.tx, kind, amount, when, c.kind, c.amount, c.when)
		}
	}
	for _, c := range []struct {
		page             int
		more, prev, next bool
	}{{1, false, false, false}, {1, true, false, true}, {2, false, true, false}, {3, true, true, true}} {
		if prev, next := pagerArrows(c.page, c.more); prev != c.prev || next != c.next {
			t.Errorf("page %d, more %v: arrows %v %v, want %v %v", c.page, c.more, prev, next, c.prev, c.next)
		}
	}
}

// TestCoinPageSendGuards: the Send click refuses an amount that does not
// parse and an empty address before asking anything; while a send runs, Send
// is disabled and a second click sends nothing; a send that goes out says so.
func TestCoinPageSendGuards(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, sendTxid: "txid"}
	pg := testPage(t, f, values.StrSend)
	for _, c := range []struct {
		name, addr, amount string
		field              *cryptomaterial.Editor
	}{{"bad amount", "addr", "1e3", &pg.amount}, {"no address", "", "0.01", &pg.address}} {
		pg.address.Editor.SetText(c.addr)
		pg.amount.Editor.SetText(c.amount)
		pg.address.SetError("")
		pg.amount.SetError("")
		frame(pg)
		pg.send.Click()
		frame(pg)
		pg.mu.Lock()
		sending := pg.sending
		pg.mu.Unlock()
		if sent := f.sent(); sending || len(sent) != 0 {
			t.Errorf("%s: sending %v, sends %v; want refused", c.name, sending, sent)
		}
		if !c.field.HasError() {
			t.Errorf("%s: no error under its field", c.name)
		}
	}

	gate := make(chan struct{})
	f.sendGate = gate
	fillSend(t, pg, "pass")
	waitFor(t, "send not started", func() bool { return len(f.sent()) > 0 })
	frame(pg)
	if pg.send.Enabled() {
		t.Error("send running: Send enabled")
	}
	pg.startup.Editor.SetText("pass")
	pg.send.Click() // the button widget takes a click while disabled: the page drops it
	frame(pg)
	close(gate)
	settle(t, pg)
	if got := f.sent(); len(got) != 1 {
		t.Errorf("a second click while sending: sends %v, want one", got)
	}
	// The message follows the send's end.
	waitFor(t, "sent: no message", func() bool {
		msg, ok := pg.Toast.Message()
		return msg == values.String(values.StrTxSent) && ok
	})
}

// TestCoinPageLines: Info's wallet status, the error lines' wording, and Next
// address's error toast.
func TestCoinPageLines(t *testing.T) {
	if got := syncLine(&libwallet.CoinWallet{Synced: true}); got != values.String(values.StrSynced) {
		t.Errorf("synced: %q", got)
	}
	want := values.String(values.StrBlockHeaderFetched) + " " + values.StringF(values.StrBlockHeaderFetchedCount, 90, 100)
	if got := syncLine(&libwallet.CoinWallet{Blocks: 90, TargetHeight: 100}); got != want {
		t.Errorf("syncing: %q, want %q", got, want)
	}
	err := errors.New(utils.ErrInvalidPassphrase)
	if got := errLine(err); got != values.String(values.StrInvalidPassphrase) {
		t.Errorf("error line %q, want the translated %q", got, values.String(values.StrInvalidPassphrase))
	}
	if got := errLine(libwallet.ErrTradingInsufficientFunds); got != values.String(values.StrInsufficientFund) {
		t.Errorf("funds short: error line %q, want %q", got, values.String(values.StrInsufficientFund))
	}
	f := &fakeCoins{running: true, nextErr: err}
	pg := testPage(t, f, values.StrReceive)
	pg.nextAddr.Click()
	frame(pg)
	waitFor(t, "Next address failing: no error toast", func() bool {
		msg, ok := pg.Toast.Message()
		return msg == values.String(values.StrInvalidPassphrase) && !ok
	})
}

// TestCoinPageInfoReads: Info reads the five newest transactions.
func TestCoinPageInfoReads(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}
	for i := range 7 {
		f.txs = append(f.txs, libwallet.CoinTx{ID: fmt.Sprint(i)})
	}
	pg := testPage(t, f, values.StrInfo)
	pg.refresh()
	if want := []string{fmt.Sprintf("%d after \"\"", recentTxs)}; !slices.Equal(f.txReads, want) || len(pg.state.txs) != recentTxs {
		t.Errorf("Info: reads %v, %d shown; want %v, %d", f.txReads, len(pg.state.txs), want, recentTxs)
	}
}

// settledReads waits up to 5 s for the page's wallet reads to stop, and
// returns their count.
func settledReads(t *testing.T, f *fakeCoins) int {
	t.Helper()
	n := f.count(&f.reads)
	deadline := time.Now().Add(5 * time.Second)
	for settled := 0; settled < 3; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("reads never settle")
		}
		if m := f.count(&f.reads); m == n {
			settled++
		} else {
			n, settled = m, 0
		}
	}
	return n
}

// TestCoinPageWakes: a shown page reads again at once after a tab switch, a
// page click, a send and Next address, and every tick on its own.
func TestCoinPageWakes(t *testing.T) {
	f := &fakeCoins{running: true, sendTxid: "txid", wallet: &libwallet.CoinWallet{Available: 1e8}}
	for i := range txsPerPage + 1 {
		f.txs = append(f.txs, libwallet.CoinTx{ID: fmt.Sprint(i)})
	}
	pg := testPage(t, f, values.StrTransactions)
	pg.tick = time.Hour
	pg.OnNavigatedTo()
	defer pg.OnNavigatedFrom()
	for _, c := range []struct {
		name string
		do   func()
	}{
		{"tab switch", func() { pg.SelectTab(values.StrTransactions) }},
		{"page click", func() { pg.nextPage.Click(); frame(pg) }},
		{"send", func() { fillSend(t, pg, "pass"); settle(t, pg) }},
		{"Next address", func() { pg.nextAddr.Click(); frame(pg) }},
	} {
		n := settledReads(t, f)
		c.do()
		waitFor(t, c.name+": no read after it", func() bool { return f.count(&f.reads) > n })
	}
	pg.OnNavigatedFrom()

	settledReads(t, f)
	pg.tick = 10 * time.Millisecond
	pg.OnNavigatedTo()
	start := f.count(&f.reads)
	waitFor(t, "tick: no reads on their own", func() bool { return f.count(&f.reads) >= start+3 })
}

// TestCoinPageFeeForm: the estimate follows "Subtract fee" alone, and the fee
// line clears while the amount does not parse or the address is empty.
func TestCoinPageFeeForm(t *testing.T) {
	f := &fakeCoins{running: true, fee: func(uint64) (uint64, uint64, error) { return 5, 1, nil }}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	asks := func(want ...string) func() bool {
		return func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Equal(f.feeAsks, want)
		}
	}
	waitFor(t, "no estimate", asks("1000000 false")) // each estimate runs off the frame
	pg.subtract.Value = true
	frame(pg)
	waitFor(t, "subtract: not estimated again", asks("1000000 false", "1000000 true"))
	fee := func() string { return feeLine(pg) }
	waitFor(t, "no fee shown", func() bool { return fee() != "" })
	for _, c := range []struct{ name, addr, amount string }{{"bad amount", "addr", "abc"}, {"no address", "", "0.01"}} {
		pg.address.Editor.SetText("addr")
		pg.amount.Editor.SetText("0.02")
		frame(pg)
		waitFor(t, c.name+": no fee before", func() bool { return fee() != "" })
		pg.address.Editor.SetText(c.addr)
		pg.amount.Editor.SetText(c.amount)
		n := f.askCount()
		frame(pg)
		if !pg.send.Enabled() {
			t.Errorf("%s: Send disabled, so a click shows no error", c.name)
		}
		time.Sleep(50 * time.Millisecond) // an estimate runs off the frame
		if got := f.askCount(); got != n {
			t.Errorf("%s: a fee asked for", c.name)
		}
		if got := fee(); got != "" {
			t.Errorf("%s: fee line %q kept", c.name, got)
		}
	}
}

// TestCoinPageStartupCheckErr: a startup password check failing for another
// reason shows on the form's error line, not under the field, and sends
// nothing.
func TestCoinPageStartupCheckErr(t *testing.T) {
	failed := errors.New("config read failed")
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, verifyErr: failed}
	pg := testPage(t, f, values.StrSend)
	fillSend(t, pg, "pass")
	settle(t, pg)
	pg.mu.Lock()
	line := pg.sendErr
	pg.mu.Unlock()
	if line != errLine(failed) || pg.startup.HasError() || len(f.sent()) != 0 {
		t.Errorf("check failing: line %q, under the field %v, sends %v; want %q, false, none", line, pg.startup.HasError(), f.sent(), errLine(failed))
	}
}

// TestCoinPageNewAddress: Receive follows the wallet's address as it changes.
func TestCoinPageNewAddress(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Address: "bcrt1qfirst"}}
	pg := testPage(t, f, values.StrReceive)
	pg.refresh()
	f.mu.Lock()
	f.wallet = &libwallet.CoinWallet{Address: "bcrt1qsecond"}
	f.mu.Unlock()
	pg.refresh()
	if got := pg.qrAddress(); got != "bcrt1qsecond" {
		t.Errorf("new address: Receive shows %q, want bcrt1qsecond", got)
	}
}

// TestCoinPageStoppedReads: with trading not running, a refresh asks core
// for nothing.
func TestCoinPageStoppedReads(t *testing.T) {
	f := &fakeCoins{wallet: &libwallet.CoinWallet{}}
	pg := testPage(t, f, values.StrInfo)
	pg.refresh()
	if n := f.count(&f.reads); n != 0 || len(f.txReads) != 0 {
		t.Errorf("stopped: %d wallet reads, transaction reads %v; want none", n, f.txReads)
	}
}

// TestCoinPageFirstState: before its first read, the page shows trading as
// the backend reports it.
func TestCoinPageFirstState(t *testing.T) {
	for _, running := range []bool{true, false} {
		if pg := testPage(t, &fakeCoins{running: running}, values.StrInfo); pg.state.running != running {
			t.Errorf("trading running %v: the page starts with %v", running, pg.state.running)
		}
	}
}

// fakeWindow counts the page's redraws; nothing else of it is used.
type fakeWindow struct {
	app.WindowNavigator
	mu      sync.Mutex
	reloads int
}

func (w *fakeWindow) Reload() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reloads++
}

func (w *fakeWindow) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reloads
}

// TestCoinPageRedraws: the shown page redraws when a read lands and when a
// fee estimate lands.
func TestCoinPageRedraws(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}}
	pg := testPage(t, f, values.StrSend)
	win := new(fakeWindow)
	pg.OnAttachedToNavigator(win)
	pg.refresh()
	if win.count() != 1 {
		t.Errorf("read: %d redraws, want 1", win.count())
	}
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	waitFor(t, "fee estimate: no redraw", func() bool { return win.count() == 2 })
}
