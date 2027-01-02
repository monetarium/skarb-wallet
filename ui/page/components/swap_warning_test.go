package components

import (
	"image"
	"strings"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// TestSwapWarningText: a row and its redeem deadline per match; the strike
// line only while one waits on the user's own step; the network line only
// for a switch, and the sync line, first, only at a start with sync off,
// where the strike line names sync rather than a quit.
func TestSwapWarningText(t *testing.T) {
	at := time.Date(2026, 12, 8, 17, 0, 0, 0, time.Local)
	sell := libwallet.ActiveMatch{Base: "VAR", Quote: "BTC", Limit: true, Sell: true, Qty: 200e8, RedeemBy: at}
	buy := libwallet.ActiveMatch{Base: "VAR", Quote: "LTC", Qty: 250_5000_0000, RedeemBy: at.Add(time.Hour)}

	got := swapWarningText([]libwallet.ActiveMatch{sell, buy}, 0, nil, WarnQuit, "", "")
	for _, want := range []string{
		"Limit sell · VAR/BTC, 200 VAR\nRedeem by 2026-12-08 17:00",
		"Market buy · VAR/LTC, 250.5 VAR\nRedeem by 2026-12-08 18:00",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "strike") || strings.Contains(got, "Swaps on") || strings.Contains(got, "sync is off") {
		t.Errorf("strike, network or sync line with none due:\n%s", got)
	}

	// Each time shows while libwallet gives it: a maker's refund time stands
	// alone once its redeem deadline has passed.
	const row, sent = "Market buy · VAR/BTC, 1 VAR", "\nRefund sent, waiting for confirmation"
	const by, from = "\nRedeem by 2026-12-08 17:00", "\nYour refund from 2026-12-08 18:00"
	refundAt := at.Add(time.Hour)
	_, off := at.Zone()
	other := time.FixedZone("not the local one", off+3600)
	for _, c := range []struct {
		name string
		m    libwallet.ActiveMatch
		want string
	}{
		{"both", libwallet.ActiveMatch{RedeemBy: at, RefundFrom: refundAt}, row + by + from},
		{"both, not in local time", libwallet.ActiveMatch{RedeemBy: at.In(other), RefundFrom: refundAt.In(other)}, row + by + from},
		{"the refund's only", libwallet.ActiveMatch{RefundFrom: refundAt}, row + from},
		{"refund sent, deadline ahead", libwallet.ActiveMatch{RedeemBy: at, RefundSent: true}, row + sent + by},
		{"refund sent, deadline past", libwallet.ActiveMatch{RefundSent: true}, row + sent},
		{"neither", libwallet.ActiveMatch{}, row},
	} {
		c.m.Base, c.m.Quote, c.m.Qty = "VAR", "BTC", 1e8
		if got := swapWarningText([]libwallet.ActiveMatch{c.m}, 0, nil, WarnQuit, "", ""); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}

	// Open orders come last, or alone.
	const orders = "Open orders: 2. VARDEX can still match them"
	if got := swapWarningText([]libwallet.ActiveMatch{sell}, 2, nil, WarnQuit, "", ""); !strings.Contains(got, by+"\n\n"+orders) {
		t.Errorf("a match and 2 orders: %q", got)
	}
	if got := swapWarningText(nil, 2, nil, WarnQuit, "", ""); !strings.HasPrefix(got, orders) {
		t.Errorf("2 orders: %q", got)
	}
	if got := swapWarningText(nil, 2, nil, WarnSyncOffAtStart, "", ""); !strings.HasPrefix(got, "Swaps do not progress while sync is off.\n\n"+orders) {
		t.Errorf("2 orders, sync off at start: %q", got)
	}

	values.SetUserLanguage(localizable.UKRAINIAN)
	got = swapWarningText([]libwallet.ActiveMatch{{Base: "VAR", Quote: "BTC", Qty: 1e8, RefundSent: true}}, 0, nil, WarnQuit, "", "")
	values.SetUserLanguage(values.DefaultLanguage)
	if want := "\nПовернення надіслано, очікується підтвердження"; !strings.HasSuffix(got, want) {
		t.Errorf("uk, refund sent: %q, want it to end with %q", got, want)
	}

	sell.OwnStepDue = true
	got = swapWarningText([]libwallet.ActiveMatch{sell, buy}, 0, nil, WarnNetworkSwitch, libutils.Mainnet.Display(), libutils.Testnet.Display())
	for _, want := range []string{"Swaps on Mainnet do not progress while Skarb is on Testnet.", "If you quit now"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "sync is off") {
		t.Errorf("network switch: a sync line in:\n%s", got)
	}
	got = swapWarningText([]libwallet.ActiveMatch{sell}, 0, nil, WarnQuit, "", "")
	if want := "If you quit now"; !strings.Contains(got, want) {
		t.Errorf("quit, a step due: no %q in:\n%s", want, got)
	}

	got = swapWarningText([]libwallet.ActiveMatch{buy}, 0, nil, WarnSyncOffAtStart, "", "")
	if want := "Swaps do not progress while sync is off.\n\nMarket buy"; !strings.HasPrefix(got, want) {
		t.Errorf("sync off at start: %q, want it to start with %q", got, want)
	}
	got = swapWarningText([]libwallet.ActiveMatch{sell}, 0, nil, WarnSyncOffAtStart, "", "")
	if want := "If sync stays off, the match can fail"; !strings.Contains(got, want) || strings.Contains(got, "quit") {
		t.Errorf("sync off at start, a step due: no %q, or a quit line, in:\n%s", want, got)
	}
	got = swapWarningText([]libwallet.ActiveMatch{sell}, 0, nil, WarnSyncOff, "", "")
	if want := "If you quit now"; !strings.Contains(got, want) || strings.Contains(got, "sync is off") {
		t.Errorf("sync off, a step due: no %q, or a sync line, in:\n%s", want, got)
	}
}

// TestOrderTypeLabel: each order type and side gets its own label.
func TestOrderTypeLabel(t *testing.T) {
	for _, tc := range []struct {
		limit, sell bool
		want        string
	}{
		{true, true, "Limit sell"},
		{true, false, "Limit buy"},
		{false, true, "Market sell"},
		{false, false, "Market buy"},
	} {
		if got := orderTypeLabel(libwallet.ActiveMatch{Limit: tc.limit, Sell: tc.sell}); got != tc.want {
			t.Errorf("limit %v, sell %v: %q, want %q", tc.limit, tc.sell, got, tc.want)
		}
	}
}

// TestSwapWarningLocalTime: the redeem deadline, kept in UTC, shows in the
// user's time zone.
func TestSwapWarningLocalTime(t *testing.T) {
	defer func(l *time.Location) { time.Local = l }(time.Local)
	time.Local = time.FixedZone("UTC+3", 3*3600)
	m := libwallet.ActiveMatch{Base: "VAR", Quote: "BTC", Qty: 1e8, RedeemBy: time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)}
	if got := swapWarningText([]libwallet.ActiveMatch{m}, 0, nil, WarnQuit, "", ""); !strings.Contains(got, "Redeem by 2026-12-08 17:00") {
		t.Errorf("deadline 14:00 UTC not shown as 17:00 at UTC+3:\n%s", got)
	}
}

// openSwaps is libwallet to the warnings.
type openSwaps struct {
	matches  []libwallet.ActiveMatch
	orders   int
	unloaded []string
}

func (f openSwaps) OpenTrades() ([]libwallet.ActiveMatch, int) { return f.matches, f.orders }
func (f openSwaps) TradingUnloadedCoins() []string             { return f.unloaded }
func (f openSwaps) NetType() libutils.NetworkType              { return libutils.Simulation }

// TestWhatIsOpen: a match, an order or a coin core did not load is alone enough
// for a quit to warn, and only a match, on hold or not, keeps the computer awake.
func TestWhatIsOpen(t *testing.T) {
	match, held := make([]libwallet.ActiveMatch, 1), []libwallet.ActiveMatch{{OnHold: "BTC"}}
	for _, c := range []struct {
		openSwaps
		nothing, awake bool
	}{
		{openSwaps{}, true, false}, {openSwaps{orders: 1}, false, false}, {openSwaps{matches: match}, false, true},
		{openSwaps{matches: match, orders: 1}, false, true}, {openSwaps{matches: held}, false, true}, {openSwaps{matches: []libwallet.ActiveMatch{{MaySleep: true}}}, false, false},
		{openSwaps{matches: []libwallet.ActiveMatch{{MaySleep: true}, {}}}, false, true}, {openSwaps{unloaded: []string{"BTC"}}, false, false},
	} {
		if nothing, awake := NothingOpen(c), SwapsActive(c.OpenTrades()); nothing != c.nothing || awake != c.awake {
			t.Errorf("%d matches, %d orders, not loaded %v: nothing open %v, awake %v", len(c.matches), c.orders, c.unloaded, nothing, awake)
		}
	}
}

// TestCoinNotLoadedWarns: with nothing open but a coin core did not load, a quit,
// sync off and a network switch each show the dialog and go on only at its button.
// The start's has nothing to go on with.
func TestCoinNotLoadedWarns(t *testing.T) {
	const held = "The LTC wallet for trading did not open, so swaps with LTC are on hold."
	for kind, want := range map[SwapWarning][]string{
		WarnQuit:          {"Swaps on hold", held, "Back", "Exit"},
		WarnSyncOff:       {"Swaps on hold", held, "Keep sync on", "Turn sync off"},
		WarnNetworkSwitch: {"Swaps on hold", "Swaps on Simulation do not progress while Skarb is on Testnet.", held, "Keep network", "Switch anyway"},
		WarnOnHoldAtStart: {"Swaps on hold", held, "Got it"},
	} {
		for _, pressed := range []key.Name{key.NameEscape, key.NameReturn} {
			nav, went := app.NewSimpleWindowNavigator(func() {}), make(chan bool, 2)
			l := &load.Load{AppInfo: &load.AppInfo{}, Theme: cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)}
			m := SwapWarningOf(l, openSwaps{unloaded: []string{"LTC"}}, nav, kind, libutils.Testnet, func() { went <- true })
			if m == nil || nav.TopModal() != m {
				t.Errorf("step %d: no dialog", kind)
				break
			}
			router := new(input.Router)
			gtx := layout.Context{Ops: new(op.Ops), Source: router.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(800, 900))}
			m.Layout(gtx)
			router.Frame(gtx.Ops)
			var drawn string
			for _, n := range router.AppendSemantics(nil) {
				drawn += "|" + n.Desc.Label
			}
			for _, w := range want {
				if !strings.Contains(drawn, w) {
					t.Errorf("step %d: no %q in %q", kind, w, drawn)
				}
			}
			m.(swapWarningModal).HandleKeyPress(gtx, &key.Event{Name: pressed, State: key.Press}) // as a click of the button
			m.Handle(gtx)
			for end := time.Now().Add(10 * time.Second); nav.TopModal() != nil; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("step %d: the dialog stays", kind)
				}
			}
			if got := len(went) == 1; got != (pressed == key.NameReturn && kind != WarnOnHoldAtStart) {
				t.Errorf("step %d, %s: went on %v", kind, pressed, got)
			}
		}
	}
}

// TestSwapWarnButtons: each step's keep and go-ahead buttons.
func TestSwapWarnButtons(t *testing.T) {
	for kind, want := range map[SwapWarning][2]string{
		WarnQuit:           {"Keep Skarb running", "Quit anyway"},
		WarnSyncOff:        {"Keep sync on", "Turn sync off"},
		WarnNetworkSwitch:  {"Keep network", "Switch anyway"},
		WarnSyncOffAtStart: {"Keep sync off", "Turn sync on"},
	} {
		b := swapWarnButtons[kind]
		if got := [2]string{values.String(b[0]), values.String(b[1])}; got != want {
			t.Errorf("step %d: buttons %q, want %q", kind, got, want)
		}
	}
}

// TestSwapsOnHold: a match whose wallet did not open is told to restart, with
// its times and without the strike line that blames a quit; one coin has one
// paragraph; a running match keeps its own lines beside it.
func TestSwapsOnHold(t *testing.T) {
	at := time.Date(2026, 12, 8, 17, 0, 0, 0, time.Local)
	held := libwallet.ActiveMatch{Base: "VAR", Quote: "BTC", Qty: 1e8, RedeemBy: at, OwnStepDue: true, OnHold: "BTC"}
	repair := held
	repair.Repairable = true
	running := libwallet.ActiveMatch{Base: "VAR", Quote: "LTC", Qty: 1e8, OwnStepDue: true}
	const (
		row  = "Market buy · VAR/BTC, 1 VAR\nRedeem by 2026-12-08 17:00"
		runs = "Market buy · VAR/LTC, 1 VAR"
		btc  = "The BTC wallet for trading did not open, so swaps with BTC are on hold. Restart Skarb as soon as you can, well before any “Redeem by” time: a swap not finished in time can lose coins and give your VARDEX account a strike. If the wallet does not open again, check that the disk has free space."
		page = "The BTC wallet for trading did not open, so swaps with BTC are on hold. Repair it on the BTC page as soon as you can, well before any “Redeem by” time: a swap not finished in time can lose coins and give your VARDEX account a strike."
		quit = "Your swap or redeem is still due. If you quit now, the match can fail and your VARDEX account can get a strike."
		sync = "Swaps do not progress while sync is off."
	)
	ltc := strings.ReplaceAll(btc, "BTC", "LTC")
	type matches = []libwallet.ActiveMatch
	for _, c := range []struct {
		name     string
		matches  matches
		unloaded []string
		kind     SwapWarning
		want     []string
	}{
		{"on hold", matches{held}, nil, WarnQuit, []string{row, btc}},
		{"on hold, to repair", matches{repair}, nil, WarnQuit, []string{row, page}},
		{"at start, to repair, another not loaded", matches{repair}, []string{"LTC"}, WarnOnHoldAtStart, []string{row, ltc, page}},
		{"two on hold for one coin", matches{held, held}, nil, WarnQuit, []string{row, row, btc}},
		{"one on hold, one running", matches{held, running}, nil, WarnQuit, []string{row, runs, btc, quit}},
		{"at start, a coin not loaded", nil, []string{"BTC"}, WarnOnHoldAtStart, []string{btc}},
		{"at start, both", matches{held}, []string{"LTC"}, WarnOnHoldAtStart, []string{row, ltc, btc}},
		{"at start, both of one coin", matches{held}, []string{"BTC"}, WarnOnHoldAtStart, []string{row, btc}},
		{"at start, one running", matches{held, running}, nil, WarnOnHoldAtStart, []string{row, runs, btc}},
		{"quit, a coin not loaded", nil, []string{"BTC"}, WarnQuit, []string{btc}},
		{"quit, a coin not loaded and one running", matches{running}, []string{"BTC"}, WarnQuit, []string{runs, btc, quit}},
		{"at start, sync off too", matches{held}, nil, WarnSyncOffAtStart, []string{sync, row, btc}},
	} {
		if got, want := swapWarningText(c.matches, 0, c.unloaded, c.kind, "", ""), strings.Join(c.want, "\n\n"); got != want {
			t.Errorf("%s: %q, want %q", c.name, got, want)
		}
	}

	for _, c := range []struct {
		name     string
		matches  matches
		orders   int
		unloaded []string
		kind     SwapWarning
		title    string
		buttons  [2]string
	}{
		{"quit, a coin not loaded", nil, 0, []string{"LTC"}, WarnQuit, "Swaps on hold", [2]string{"Back", "Exit"}},
		{"quit, a coin not loaded, open orders", nil, 1, []string{"LTC"}, WarnQuit, "You have open orders", [2]string{"Keep Skarb running", "Quit anyway"}},
		{"quit, a coin not loaded, one on hold", matches{held}, 1, []string{"LTC"}, WarnQuit, "Swaps on hold", [2]string{"Back", "Exit"}},
		{"quit, a coin not loaded, one running", matches{running}, 0, []string{"BTC"}, WarnQuit, "A swap is in progress", [2]string{"Keep Skarb running", "Quit anyway"}},
		{"sync off, a coin not loaded", nil, 0, []string{"LTC"}, WarnSyncOff, "Swaps on hold", [2]string{"Keep sync on", "Turn sync off"}},
		{"network switch, a coin not loaded", nil, 0, []string{"LTC"}, WarnNetworkSwitch, "Swaps on hold", [2]string{"Keep network", "Switch anyway"}},
		{"quit, all on hold", matches{held}, 0, nil, WarnQuit, "Swaps on hold", [2]string{"Back", "Exit"}},
		{"quit, one running", matches{held, running}, 0, nil, WarnQuit, "A swap is in progress", [2]string{"Keep Skarb running", "Quit anyway"}},
		{"quit, open orders", nil, 1, nil, WarnQuit, "You have open orders", [2]string{"Keep Skarb running", "Quit anyway"}},
		{"sync off, all on hold", matches{held}, 0, nil, WarnSyncOff, "Swaps on hold", [2]string{"Keep sync on", "Turn sync off"}},
		{"network switch, all on hold", matches{held}, 0, nil, WarnNetworkSwitch, "Swaps on hold", [2]string{"Keep network", "Switch anyway"}},
		{"at start", nil, 0, []string{"BTC"}, WarnOnHoldAtStart, "Swaps on hold", [2]string{"", "Got it"}},
		{"at start, all on hold", matches{held}, 0, nil, WarnOnHoldAtStart, "Swaps on hold", [2]string{"", "Got it"}},
		{"at start, one running", matches{held, running}, 0, nil, WarnOnHoldAtStart, "Swaps on hold", [2]string{"", "Got it"}},
		{"at start, to repair", matches{running, repair}, 0, nil, WarnOnHoldAtStart, "Swaps on hold", [2]string{"Got it", "Repair wallet"}},
		{"at start, to repair, a coin not loaded", matches{repair}, 0, []string{"BTC"}, WarnOnHoldAtStart, "Swaps on hold", [2]string{"Got it", "Repair wallet"}},
		{"quit, to repair", matches{repair}, 0, nil, WarnQuit, "Swaps on hold", [2]string{"Back", "Exit"}},
		{"quit, one running, one to repair", matches{running, repair}, 0, nil, WarnQuit, "A swap is in progress", [2]string{"Keep Skarb running", "Quit anyway"}},
		{"sync off, to repair", matches{repair}, 0, nil, WarnSyncOff, "Swaps on hold", [2]string{"Keep sync on", "Turn sync off"}},
		{"network switch, to repair", matches{repair}, 0, nil, WarnNetworkSwitch, "Swaps on hold", [2]string{"Keep network", "Switch anyway"}},
	} {
		title, b := swapWarningLabels(c.matches, c.orders, c.unloaded, c.kind)
		got := [2]string{values.String(b[0]), values.String(b[1])}
		if values.String(title) != c.title || got != c.buttons {
			t.Errorf("%s: %q, %q", c.name, values.String(title), got)
		}
	}

	for _, c := range []struct {
		name     string
		matches  matches
		orders   int
		unloaded []string
		kind     SwapWarning
		want     bool
	}{
		{"start, nothing on hold", matches{running}, 1, nil, WarnOnHoldAtStart, false},
		{"start, one on hold", matches{running, held}, 0, nil, WarnOnHoldAtStart, true},
		{"start, a coin not loaded", nil, 0, []string{"BTC"}, WarnOnHoldAtStart, true},
		{"quit, one on hold", matches{held}, 0, nil, WarnQuit, true},
		{"quit, nothing", nil, 0, nil, WarnQuit, false},
		{"quit, a coin not loaded", nil, 0, []string{"BTC"}, WarnQuit, true},
		{"sync off, a coin not loaded", nil, 0, []string{"BTC"}, WarnSyncOff, true},
		{"network switch, a coin not loaded", nil, 0, []string{"BTC"}, WarnNetworkSwitch, true},
		{"sync off at start, only a coin not loaded", nil, 0, []string{"BTC"}, WarnSyncOffAtStart, false},
	} {
		if got := swapWarningDue(c.matches, c.orders, c.unloaded, c.kind); got != c.want {
			t.Errorf("%s: shown %v, want %v", c.name, got, c.want)
		}
	}

	defer values.SetUserLanguage(values.DefaultLanguage)
	values.SetUserLanguage(localizable.UKRAINIAN)
	const uk = "Гаманець BTC для торгівлі не відкрився, тож свопи з BTC призупинено. Перезапустіть Skarb якнайшвидше, задовго до часу «Забрати до», якщо його вказано: якщо своп не завершити вчасно, можна втратити монети, а на ваш акаунт VARDEX може бути записано порушення. Якщо гаманець знову не відкриється, перевірте, чи є на диску вільне місце."
	title, _ := swapWarningLabels(nil, 0, []string{"BTC"}, WarnOnHoldAtStart)
	if got := swapWarningText(nil, 0, []string{"BTC"}, WarnOnHoldAtStart, "", ""); got != uk || values.String(title) != "Свопи призупинено" {
		t.Errorf("in Ukrainian: %q, %q", values.String(title), got)
	}
}
