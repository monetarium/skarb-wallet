//go:build !android && !ios

package trading

import (
	"image"
	"testing"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// typed is a field with the password typed into it, key by key; undo empties
// it by way of empty and gives what an undo then brings back.
type typed struct {
	t      *testing.T
	field  *cryptomaterial.Editor
	router *input.Router
}

func typePassword(t *testing.T, field *cryptomaterial.Editor) *typed {
	t.Helper()
	f := &typed{t, field, new(input.Router)}
	field.SetFocus()
	f.frame()
	f.frame()
	for _, letter := range "pass" {
		f.router.Queue(key.EditEvent{Range: key.Range{Start: 1 << 20, End: 1 << 20}, Text: string(letter)})
		f.frame()
	}
	if got := field.Editor.Text(); got != "pass" {
		t.Fatalf("typed %q", got)
	}
	return f
}

func (f *typed) frame() {
	gtx := layout.Context{Ops: new(op.Ops), Source: f.router.Source(), Constraints: layout.Exact(image.Pt(400, 100))}
	f.field.Layout(gtx)
	f.router.Frame(gtx.Ops)
}

func (f *typed) undo(empty func()) string {
	f.t.Helper()
	empty()
	if got := f.field.Editor.Text(); got != "" {
		f.t.Fatalf("emptied: %q", got)
	}
	f.field.SetFocus() // the pages' test frames have no input, so no focus either
	f.frame()
	f.frame()
	for range 5 {
		f.router.Queue(key.Event{Name: "Z", Modifiers: key.ModShortcut, State: key.Press}, key.Event{Name: "Z", Modifiers: key.ModShortcut, State: key.Release})
		f.frame()
		if got := f.field.Editor.Text(); got != "" {
			return got
		}
	}
	return ""
}

// TestStartupFieldUndo: an undo in an emptied password field brings nothing
// back, wherever it is emptied; in one whose text is only cleared it does.
func TestStartupFieldUndo(t *testing.T) {
	coin := testPage(t, &fakeCoins{}, values.StrSend)
	plain := typePassword(t, &coin.startup)
	if got := plain.undo(func() { coin.startup.Editor.SetText("") }); got == "" {
		t.Fatal("an undo brings back nothing in a field only cleared: this test shows nothing")
	}

	coin.startup = startupField(coin.Theme)
	f := typePassword(t, &coin.startup)
	kept := coin.startup.Editor
	emptyStartup(coin.Theme, &coin.startup)
	f.frame()
	f.frame()
	e := coin.startup.Editor
	if !f.router.Source().Focused(e) || e.Mask == 0 || !e.SingleLine || e.InputHint != key.HintPassword {
		t.Errorf("emptied: focused %v, mask %q, one line %v, hint %v", f.router.Source().Focused(e), e.Mask, e.SingleLine, e.InputHint)
	}
	if got := kept.Text(); got != "" {
		t.Errorf("the field replaced keeps %q", got)
	}
}

// TestCoinPageUndo: a send, a tab switch and leaving the page each empty the
// field for good.
func TestCoinPageUndo(t *testing.T) {
	f := &fakeCoins{running: true, sendTxid: "txid", wallet: &libwallet.CoinWallet{Available: 1e8}}
	for name, empty := range map[string]func(pg *CoinPage){
		"a send": func(pg *CoinPage) {
			fillSend(t, pg, "pass")
			settle(t, pg)
			if len(f.sends) != 1 {
				t.Errorf("sent %q", f.sends)
			}
		},
		"a tab switch":  func(pg *CoinPage) { pg.SelectTab(values.StrInfo) },
		"the page left": func(pg *CoinPage) { pg.OnNavigatedFrom() },
	} {
		pg := testPage(t, f, values.StrSend)
		pg.refresh()
		if got := typePassword(t, &pg.startup).undo(func() { empty(pg) }); got != "" {
			t.Errorf("%s: an undo brings back %q", name, got)
		}
	}
}

// TestBondPageUndo: so do a bond posted and leaving the Bond page.
func TestBondPageUndo(t *testing.T) {
	for name, empty := range map[string]func(pg *BondPage){
		"a bond posted": func(pg *BondPage) {
			pg.post.Click()
			bondFrame(pg)
			bondSettle(t, pg)
		},
		"the page left": func(pg *BondPage) { pg.OnNavigatedFrom() },
	} {
		pg := bondPage(t, &fakeBond{status: noAccount()})
		if got := typePassword(t, &pg.startup).undo(func() { empty(pg) }); got != "" {
			t.Errorf("%s: an undo brings back %q", name, got)
		}
	}
}

// TestOrderDialogUndo: so does Confirm.
func TestOrderDialogUndo(t *testing.T) {
	f := &fakeOrders{placing: func() error { return libwallet.ErrTradingInsufficientFunds }}
	win := new(modalWindow)
	m := newOrderModal(marketsPage(t, formMarkets()).Load, f, orderTerms{}, nil, func() {})
	m.OnAttachedToNavigator(win)
	handle := func() { m.Handle(layout.Context{Ops: new(op.Ops)}) }
	got := typePassword(t, &m.startup).undo(func() {
		handle()
		m.btnConfirm.Click()
		handle()
		waitFor(t, "no refusal", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.err != "" })
		handle()
	})
	if got != "" {
		t.Errorf("an undo brings back %q", got)
	}
}
