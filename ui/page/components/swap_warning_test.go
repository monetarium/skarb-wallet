package components

import (
	"strings"
	"testing"
	"time"

	"github.com/monetarium/skarb-wallet/libwallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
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

	got := swapWarningText([]libwallet.ActiveMatch{sell, buy}, 0, WarnQuit, "", "")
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
		if got := swapWarningText([]libwallet.ActiveMatch{c.m}, 0, WarnQuit, "", ""); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}

	// Open orders come last, or alone.
	const orders = "Open orders: 2. VARDEX can still match them"
	if got := swapWarningText([]libwallet.ActiveMatch{sell}, 2, WarnQuit, "", ""); !strings.Contains(got, by+"\n\n"+orders) {
		t.Errorf("a match and 2 orders: %q", got)
	}
	if got := swapWarningText(nil, 2, WarnQuit, "", ""); !strings.HasPrefix(got, orders) {
		t.Errorf("2 orders: %q", got)
	}
	if got := swapWarningText(nil, 2, WarnSyncOffAtStart, "", ""); !strings.HasPrefix(got, "Swaps do not progress while sync is off.\n\n"+orders) {
		t.Errorf("2 orders, sync off at start: %q", got)
	}

	values.SetUserLanguage(localizable.UKRAINIAN)
	got = swapWarningText([]libwallet.ActiveMatch{{Base: "VAR", Quote: "BTC", Qty: 1e8, RefundSent: true}}, 0, WarnQuit, "", "")
	values.SetUserLanguage(values.DefaultLanguage)
	if want := "\nПовернення надіслано, очікується підтвердження"; !strings.HasSuffix(got, want) {
		t.Errorf("uk, refund sent: %q, want it to end with %q", got, want)
	}

	sell.OwnStepDue = true
	got = swapWarningText([]libwallet.ActiveMatch{sell, buy}, 0, WarnNetworkSwitch, libutils.Mainnet.Display(), libutils.Testnet.Display())
	for _, want := range []string{"Swaps on Mainnet do not progress while Skarb is on Testnet.", "If you quit now"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "sync is off") {
		t.Errorf("network switch: a sync line in:\n%s", got)
	}
	got = swapWarningText([]libwallet.ActiveMatch{sell}, 0, WarnQuit, "", "")
	if want := "If you quit now"; !strings.Contains(got, want) {
		t.Errorf("quit, a step due: no %q in:\n%s", want, got)
	}

	got = swapWarningText([]libwallet.ActiveMatch{buy}, 0, WarnSyncOffAtStart, "", "")
	if want := "Swaps do not progress while sync is off.\n\nMarket buy"; !strings.HasPrefix(got, want) {
		t.Errorf("sync off at start: %q, want it to start with %q", got, want)
	}
	got = swapWarningText([]libwallet.ActiveMatch{sell}, 0, WarnSyncOffAtStart, "", "")
	if want := "If sync stays off, the match can fail"; !strings.Contains(got, want) || strings.Contains(got, "quit") {
		t.Errorf("sync off at start, a step due: no %q, or a quit line, in:\n%s", want, got)
	}
	got = swapWarningText([]libwallet.ActiveMatch{sell}, 0, WarnSyncOff, "", "")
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
	if got := swapWarningText([]libwallet.ActiveMatch{m}, 0, WarnQuit, "", ""); !strings.Contains(got, "Redeem by 2026-12-08 17:00") {
		t.Errorf("deadline 14:00 UTC not shown as 17:00 at UTC+3:\n%s", got)
	}
}

// TestWhatIsOpen: a match or an order alone is enough for the warning, and only
// a match keeps the computer awake.
func TestWhatIsOpen(t *testing.T) {
	match := make([]libwallet.ActiveMatch, 1)
	for _, c := range []struct {
		matches        []libwallet.ActiveMatch
		orders         int
		nothing, awake bool
	}{{nil, 0, true, false}, {nil, 1, false, false}, {match, 0, false, true}, {match, 1, false, true}} {
		if nothing, awake := NothingOpen(c.matches, c.orders), SwapsActive(c.matches, c.orders); nothing != c.nothing || awake != c.awake {
			t.Errorf("%d matches, %d orders: nothing open %v, awake %v", len(c.matches), c.orders, nothing, awake)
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
