package send

import (
	"image"
	"runtime"
	"slices"
	"testing"
	"time"

	"gioui.org/f32"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/page/components"
)

// sizeWallet reports the address each size is computed for; any call not
// listed here panics.
type sizeWallet struct {
	sharedW.Asset
	sized chan string
	coins []*sharedW.UnspentOutput
}

func (w sizeWallet) GetAssetType() libutils.AssetType { return libutils.DCRWalletAsset }
func (w sizeWallet) IsAddressValid(string) bool       { return true }
func (w sizeWallet) GetAccountsRaw() (*sharedW.Accounts, error) {
	return &sharedW.Accounts{}, nil
}
func (w sizeWallet) UnspentOutputs(int32) ([]*sharedW.UnspentOutput, error) { return w.coins, nil }
func (w sizeWallet) ComputeTxSizeEstimation(address string, _ []*sharedW.UnspentOutput) (int, error) {
	w.sized <- address
	return 0, nil
}

// sizePage is a send page of w, as far as the coin selection page needs it.
func sizePage(w sizeWallet) *Page {
	l := &load.Load{
		AppInfo: &load.AppInfo{AssetsManager: &libwallet.AssetsManager{Assets: new(libwallet.Assets)}},
		Theme:   cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false),
	}
	rp := newRecipient(l, w, nil, 0, nil)
	rp.sendDestination.walletDropdown.Setup(w)
	return &Page{
		selectedWallet:  w,
		recipients:      []*recipient{rp},
		accountDropdown: components.NewAccountDropdown(l).Setup(w, &sharedW.Account{}),
	}
}

// TestCoinSelectionAddress: the coin selection page computes each size for the
// address it was opened with, whatever happens to the send page's field.
func TestCoinSelectionAddress(t *testing.T) {
	// One thread: the goroutine starts only after the field has changed.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	w := sizeWallet{sized: make(chan string, 10)}
	sendPage := sizePage(w)
	rp := sendPage.recipients[0]
	address := rp.sendDestination.destinationAddressEditor.Editor
	address.SetText("typed")
	pg := NewManualCoinSelectionPage(rp.Load, sendPage)
	pg.OnAttachedToNavigator(app.NewSimpleWindowNavigator(func() {}))
	pg.OnNavigatedTo()
	defer pg.OnNavigatedFrom()
	address.SetText("changed")
	for range 2 { // as the page is made and as its coins are loaded
		select {
		case got := <-w.sized:
			if got != "typed" {
				t.Errorf("size computed for the address %q, want %q", got, "typed")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no size computed")
		}
	}
}

// TestCoinSelectionTellsCoins: of two coins with the same transaction, or the
// same output number, only the picked one is shown picked, and clearing one
// leaves the other.
func TestCoinSelectionTellsCoins(t *testing.T) {
	testCoinSelection(t, []*sharedW.UnspentOutput{{TxID: "tx", Vout: 0, Amount: dcr.Amount(1e8)}, {TxID: "tx", Vout: 1, Amount: dcr.Amount(2e8)}})
	testCoinSelection(t, []*sharedW.UnspentOutput{{TxID: "tx", Vout: 1, Amount: dcr.Amount(1e8)}, {TxID: "other", Vout: 1, Amount: dcr.Amount(2e8)}})
}

func testCoinSelection(t *testing.T, coins []*sharedW.UnspentOutput) {
	t.Helper()
	w := sizeWallet{sized: make(chan string, 100), coins: coins}
	sendPage := sizePage(w)
	sendPage.recipients[0].sendDestination.destinationAddressEditor.Editor.SetText("typed")
	sendPage.selectedUTXOs = selectedUTXOsInfo{sourceAccount: sendPage.accountDropdown.SelectedAccount(), selectedUTXOs: coins[1:]}
	pg := NewManualCoinSelectionPage(sendPage.recipients[0].Load, sendPage)
	pg.OnAttachedToNavigator(app.NewSimpleWindowNavigator(func() {}))
	if err := pg.fetchAccountsInfo(); err != nil {
		t.Fatal(err)
	}
	check := func(what string, ticked ...bool) {
		t.Helper()
		var want []*sharedW.UnspentOutput
		for i, on := range ticked {
			if got := pg.accountUTXOs.Details[i].checkbox.CheckBox.Value; got != on {
				t.Errorf("%s: coin %d ticked %v, want %v", what, i, got, on)
			}
			if on {
				want = append(want, coins[i])
			}
		}
		got := slices.SortedFunc(slices.Values(pg.selectedUTXOrows), func(a, b *sharedW.UnspentOutput) int { return slices.Index(coins, a) - slices.Index(coins, b) })
		if !slices.Equal(got, want) {
			t.Errorf("%s: %d coins picked, want %d", what, len(got), len(want))
		}
	}
	click := func(i int) {
		router, ops := new(input.Router), new(op.Ops)
		gtx := layout.Context{Ops: ops, Source: router.Source(), Constraints: layout.Exact(image.Pt(40, 40))}
		pg.accountUTXOs.Details[i].checkbox.Layout(gtx)
		router.Frame(ops)
		at := f32.Pt(10, 10)
		router.Queue(
			pointer.Event{Kind: pointer.Press, Buttons: pointer.ButtonPrimary, Source: pointer.Mouse, Position: at},
			pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: at},
		)
		pg.HandleUserInteractions(gtx)
	}
	check("opened", false, true)
	click(0)
	check("both picked", true, true)
	click(0)
	check("the first cleared", false, true)
	click(0)
	check("both picked again", true, true)
	click(1)
	check("the second cleared", true, false)
}
