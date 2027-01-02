package root

import (
	"errors"
	"image"
	"slices"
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
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/page/components"
)

// fakeWallet answers the questions auto-sync asks and records what is
// saved; any other call panics.
type fakeWallet struct {
	sharedW.Asset
	autoSync, connected, locked, watchOnly, discovered bool
	saved                                              map[string]any
}

func (w fakeWallet) SaveUserConfigValue(key string, value any) { w.saved[key] = value }

// ReadBoolConfigValueForKey reads autoSync as a saved true; with it false the
// key is unset, so the caller's default applies.
func (w fakeWallet) ReadBoolConfigValueForKey(key string, def bool) bool {
	if key == sharedW.AutoSyncConfigKey && w.autoSync {
		return true
	}
	return def
}
func (w fakeWallet) IsConnectedToNetwork() bool       { return w.connected }
func (w fakeWallet) IsLocked() bool                   { return w.locked }
func (w fakeWallet) IsWatchingOnlyWallet() bool       { return w.watchOnly }
func (w fakeWallet) ContainsDiscoveredAccounts() bool { return w.discovered }

// TestSyncOffAtStart: the trading wallet counts as without sync at start
// unless it syncs already or auto-sync starts it.
func TestSyncOffAtStart(t *testing.T) {
	for _, c := range []struct {
		name string
		w    sharedW.Asset
		want bool
	}{
		{"no trading wallet", nil, false},
		{"syncing", fakeWallet{connected: true}, false},
		{"auto-sync starts it", fakeWallet{autoSync: true, locked: true, discovered: true}, false},
		{"auto-sync starts a watch-only wallet", fakeWallet{autoSync: true, locked: true, watchOnly: true}, false},
		{"auto-sync starts an unlocked wallet", fakeWallet{autoSync: true}, false},
		{"auto-sync not set", fakeWallet{discovered: true}, true},
		{"auto-sync skips it, locked with no accounts found", fakeWallet{autoSync: true, locked: true}, true},
	} {
		if got := syncOffAtStart(c.w); got != c.want {
			t.Errorf("%s: sync off %v, want %v", c.name, got, c.want)
		}
	}
}

// TestFirstAtStart: one warning at a start; a wallet that did not open still
// shows its own when sync is off with nothing the sync warning would name.
func TestFirstAtStart(t *testing.T) {
	const sync, held = components.WarnSyncOffAtStart, components.WarnOnHoldAtStart
	for _, c := range []struct {
		name             string
		syncOff, syncDue bool
		want             []components.SwapWarning
	}{
		{"sync on", false, true, []components.SwapWarning{held}},
		{"sync off", true, true, []components.SwapWarning{sync}},
		{"sync off, nothing open", true, false, []components.SwapWarning{sync, held}},
	} {
		var asked []components.SwapWarning
		firstAtStart(c.syncOff, func(k components.SwapWarning) bool { asked = append(asked, k); return k == sync && c.syncDue })
		if !slices.Equal(asked, c.want) {
			t.Errorf("%s: asked for %v, want %v", c.name, asked, c.want)
		}
	}
}

// fakeSwaps is libwallet to the start's warning.
type fakeSwaps struct {
	matches  []libwallet.ActiveMatch
	orders   int
	unloaded []string
}

func (f fakeSwaps) OpenTrades() ([]libwallet.ActiveMatch, int) { return f.matches, f.orders }
func (f fakeSwaps) TradingUnloadedCoins() []string             { return f.unloaded }
func (f fakeSwaps) NetType() libutils.NetworkType              { return libutils.Simulation }

// TestWarnSwaps: the dialog a start shows for what is open, and what its
// button does.
func TestWarnSwaps(t *testing.T) {
	const (
		held    = "The %s wallet for trading did not open, so swaps with %s are on hold."
		syncOff = "Swaps do not progress while sync is off."
	)
	btc, ltc := strings.ReplaceAll(held, "%s", "BTC"), strings.ReplaceAll(held, "%s", "LTC")
	running := libwallet.ActiveMatch{Base: "VAR", Quote: "BTC", Qty: 1e8}
	onHold := running
	onHold.OnHold = "BTC"
	toRepair := onHold
	toRepair.Repairable = true
	varHeld := onHold
	varHeld.OnHold = "VAR"
	ltcToRepair := toRepair
	ltcToRepair.Quote, ltcToRepair.OnHold = "LTC", "LTC"
	off, on := fakeWallet{saved: map[string]any{}}, fakeWallet{connected: true}
	for _, c := range []struct {
		name  string
		w     sharedW.Asset
		f     fakeSwaps
		want  []string // none: no dialog
		syncs bool     // the button turns sync on
		opens string   // in the dialog the button opens
	}{
		{"a swap runs", on, fakeSwaps{matches: []libwallet.ActiveMatch{running}}, nil, false, ""},
		{"a swap on hold", on, fakeSwaps{matches: []libwallet.ActiveMatch{onHold}}, []string{"Swaps on hold", "Market buy · VAR/BTC, 1 VAR", btc, "Got it"}, false, ""},
		{"a swap on hold, to repair", on, fakeSwaps{matches: []libwallet.ActiveMatch{running, toRepair}}, []string{"Swaps on hold", btc, "Repair it on the BTC page", "Got it", "Repair wallet"}, false, "Repair the BTC wallet"},
		{"two to repair, one dialog at a time", on, fakeSwaps{matches: []libwallet.ActiveMatch{toRepair, ltcToRepair}}, []string{btc, ltc, "Repair wallet"}, false, "Repair the BTC wallet"},
		{"one no repair helps, one to repair", on, fakeSwaps{matches: []libwallet.ActiveMatch{varHeld, toRepair}}, []string{btc, "Repair wallet"}, false, "Repair the BTC wallet"},
		{"sync off", off, fakeSwaps{matches: []libwallet.ActiveMatch{running}}, []string{"A swap is in progress", syncOff, "Market buy · VAR/BTC, 1 VAR", "Keep sync off", "Turn sync on"}, true, ""},
		{"sync off, an open order", off, fakeSwaps{orders: 1}, []string{"You have open orders", syncOff, "Open orders: 1.", "Turn sync on"}, true, ""},
		{"sync off, a coin not loaded too", off, fakeSwaps{matches: []libwallet.ActiveMatch{running}, unloaded: []string{"LTC"}}, []string{"A swap is in progress", syncOff, ltc, "Turn sync on"}, true, ""},
		{"sync off, only a coin not loaded", off, fakeSwaps{unloaded: []string{"LTC"}}, []string{"Swaps on hold", ltc, "Got it"}, false, ""},
		{"a coin not loaded, no trading wallet", nil, fakeSwaps{unloaded: []string{"LTC"}}, []string{"Swaps on hold", ltc, "Got it"}, false, ""},
	} {
		th := cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)
		nav := app.NewSimpleWindowNavigator(func() {})
		toggled := make(chan sharedW.Asset, 1)
		warnSwaps(&load.Load{AppInfo: &load.AppInfo{}, Theme: th}, c.f, nav, c.w, func(w sharedW.Asset, _ load.NeedUnlockRestore) { toggled <- w })
		m := nav.TopModal()
		if m == nil || c.want == nil {
			if m != nil || c.want != nil {
				t.Errorf("%s: a dialog %v, want %v", c.name, m != nil, c.want != nil)
			}
			continue
		}
		draw := func(m app.Modal) (gtx layout.Context, drawn []string) {
			router := new(input.Router)
			gtx = layout.Context{Ops: new(op.Ops), Source: router.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(800, 900))}
			m.Layout(gtx)
			router.Frame(gtx.Ops)
			for _, n := range router.AppendSemantics(nil) {
				drawn = append(drawn, n.Desc.Label)
			}
			return gtx, drawn
		}
		gtx, drawn := draw(m)
		for _, want := range c.want {
			if !strings.Contains(strings.Join(drawn, "|"), want) {
				t.Errorf("%s: no %q in %q", c.name, want, drawn)
			}
		}
		m.(interface {
			HandleKeyPress(layout.Context, *key.Event)
		}).HandleKeyPress(gtx, &key.Event{Name: key.NameReturn, State: key.Press}) // as a click of the button
		m.Handle(gtx)
		for end := time.Now().Add(10 * time.Second); nav.TopModal() == m; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: the dialog stays", c.name)
			}
		}
		if next := nav.TopModal(); (next != nil) != (c.opens != "") {
			t.Errorf("%s: a dialog after the button %v, want %q", c.name, next != nil, c.opens)
		} else if next != nil {
			if _, drawn := draw(next); !slices.Contains(drawn, c.opens) {
				t.Errorf("%s: the button opens %q, want %q", c.name, drawn, c.opens)
			}
		}
		if got := len(toggled) == 1; got != c.syncs {
			t.Errorf("%s: sync turned on %v, want %v", c.name, got, c.syncs)
		}
	}
}

// TestOverviewSelected: Overview is highlighted only while neither a wallet
// nor a Trading coin page is open.
func TestOverviewSelected(t *testing.T) {
	for _, c := range []struct {
		name     string
		walletID int
		coinOpen bool
		want     bool
	}{
		{"Overview open", -1, false, true},
		{"a wallet open", 3, false, false},
		{"a coin page open", -1, true, false},
	} {
		if got := overviewSelected(c.walletID, c.coinOpen); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestTurnSyncOn: "Turn sync on" runs the sync switch and saves its outcome
// as the wallet's auto-sync choice, as the switch's other callers do; a
// running sync is not toggled off.
func TestTurnSyncOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		w := fakeWallet{saved: map[string]any{}}
		var toggled int
		turnSyncOn(w, func(got sharedW.Asset, unlock load.NeedUnlockRestore) {
			toggled++
			unlock(on)
		})
		if toggled != 1 || w.saved[sharedW.AutoSyncConfigKey] != on {
			t.Errorf("sync started %v: toggled %d, saved auto-sync %v; want 1, %v", on, toggled, w.saved[sharedW.AutoSyncConfigKey], on)
		}
	}
	w := fakeWallet{connected: true, saved: map[string]any{}}
	turnSyncOn(w, func(sharedW.Asset, load.NeedUnlockRestore) { t.Error("a running sync toggled") })
}

// syncWallet is a wallet whose sync start returns syncErr.
type syncWallet struct {
	sharedW.Asset
	locked, connected bool
	passErr, syncErr  error
}

func (w *syncWallet) IsLocked() bool             { return w.locked }
func (w *syncWallet) IsConnectedToNetwork() bool { return w.connected }
func (w *syncWallet) GetWalletName() string      { return "w" }
func (w *syncWallet) LockWallet()                { w.locked = true }
func (w *syncWallet) SpvSync() error             { return w.syncErr }
func (w *syncWallet) UnlockWallet(string) error {
	if w.passErr == nil {
		w.locked = false
	}
	return w.passErr
}

// TestUnlockForSync: a wallet unlocked only to start its sync is locked again
// if the sync does not start.
func TestUnlockForSync(t *testing.T) {
	failed := errors.New("failed")
	for _, c := range []struct {
		name       string
		w          syncWallet
		wantLocked bool
	}{
		{"sync refused", syncWallet{locked: true, syncErr: failed}, true},
		{"sync started", syncWallet{locked: true}, false},
		{"sync refused, unlocked before", syncWallet{syncErr: failed}, false},
		{"another sync runs", syncWallet{locked: true, connected: true, syncErr: failed}, false},
		{"wrong password", syncWallet{locked: true, passErr: failed}, true},
	} {
		start, err := unlockForSync(&c.w, "pass")
		if err != c.w.passErr {
			t.Errorf("%s: error %v, want %v", c.name, err, c.w.passErr)
		}
		if err == nil {
			start()
		}
		if c.w.locked != c.wantLocked {
			t.Errorf("%s: locked %v, want %v", c.name, c.w.locked, c.wantLocked)
		}
	}
}

// promptWallet is a locked wallet with no accounts found: the sync switch asks
// for its password.
type promptWallet struct {
	syncWallet
	password string
	relocked chan struct{}
}

func (w *promptWallet) UnlockWallet(password string) error {
	w.password = password
	return w.syncWallet.UnlockWallet(password)
}

func (w *promptWallet) IsWatchingOnlyWallet() bool       { return false }
func (w *promptWallet) ContainsDiscoveredAccounts() bool { return false }
func (w *promptWallet) LockWallet()                      { close(w.relocked) }

// TestSyncPromptLocksAgain: the password typed into the sync switch's dialog
// unlocks the wallet only for its sync.
func TestSyncPromptLocksAgain(t *testing.T) {
	th := cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)
	hp := NewHomePage(&load.Load{AppInfo: &load.AppInfo{}, Theme: th})
	nav := app.NewSimpleWindowNavigator(func() {})
	hp.OnAttachedToNavigator(nav)
	w := &promptWallet{
		syncWallet: syncWallet{locked: true, syncErr: errors.New("no sync")},
		relocked:   make(chan struct{}),
	}
	hp.toggleWalletSync(w, nil)
	prompt := nav.TopModal()
	if prompt == nil {
		t.Fatal("the sync switch did not ask for the password")
	}
	router := new(input.Router)
	gtx := layout.Context{Ops: new(op.Ops), Source: router.Source(), Now: time.Now(),
		Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(800, 600))}
	frame := func() {
		prompt.Handle(gtx)
		prompt.Layout(gtx)
		router.Frame(gtx.Ops)
		gtx.Ops.Reset()
	}
	frame()
	frame() // the password field has the focus from here
	router.Queue(key.EditEvent{Text: "pass"})
	frame()
	router.Queue(key.Event{Name: key.NameReturn, State: key.Press})
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		frame() // the dialog takes the key in a later frame
		select {
		case <-w.relocked:
			if w.password != "pass" {
				t.Errorf("the wallet got the password %q, want %q", w.password, "pass")
			}
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Error("the wallet stays unlocked after its sync did not start")
}
