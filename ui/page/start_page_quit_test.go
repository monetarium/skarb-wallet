package page

import (
	"context"
	"image"
	"path/filepath"
	"slices"
	"testing"

	"gioui.org/io/input"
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
	"github.com/monetarium/skarb-wallet/ui/modal"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// TestShutdownPage: the page of a quit says so in the app's language and closes
// the open dialogs, with a wallet open or none. A normal start still opens the
// wallets and leaves a dialog, its password, alone.
func TestShutdownPage(t *testing.T) {
	dir := t.TempDir()
	mgr, err := libwallet.NewAssetsManager(dir, filepath.Join(dir, "logs"), libutils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	l := &load.Load{AppInfo: &load.AppInfo{AssetsManager: mgr}, Theme: cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)}
	t.Cleanup(func() { values.SetUserLanguage(values.DefaultLanguage) })

	check := func(name string, quitting bool, line string, dialogs int) {
		t.Helper()
		values.SetUserLanguage(localizable.UKRAINIAN)
		want := values.String(line)
		nav := app.NewSimpleWindowNavigator(func() {})
		nav.ShowModal(modal.NewCustomModal(l).Title("one"))
		nav.ShowModal(modal.NewCustomModal(l).Title("two"))
		pg := NewStartPage(context.Background(), l, quitting).(*startPage)
		pg.OnAttachedToNavigator(nav)
		if quitting {
			pg.OnNavigatedTo()
		} else { // as OnNavigatedTo leaves it with a wallet, before the password
			if got := values.String(line); got == want {
				t.Errorf("%s: %q, not the language its list shows", name, got)
			}
			pg.currentPageIndex, pg.loading = -1, true
			values.SetUserLanguage(localizable.UKRAINIAN)
		}

		router := new(input.Router)
		gtx := layout.Context{Ops: new(op.Ops), Source: router.Source(), Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(1200, 800))}
		pg.Layout(gtx)
		router.Frame(gtx.Ops)
		var drawn []string
		for _, n := range router.AppendSemantics(nil) {
			drawn = append(drawn, n.Desc.Label)
		}
		if !slices.Contains(drawn, want) {
			t.Errorf("%s: drawn %q, want %q", name, drawn, want)
		}
		left := 0
		for m := nav.TopModal(); m != nil; m = nav.TopModal() {
			nav.DismissModal(m.ID())
			left++
		}
		if left != dialogs {
			t.Errorf("%s: %d dialogs left, want %d", name, left, dialogs)
		}
	}

	check("quit, no wallet", true, values.StrClosingWallet, 0)
	check("start, no wallet", false, values.StrLoading, 2)
	if _, err := mgr.CreateNewDCRWallet("w", "pass", sharedW.PassphraseTypePass, sharedW.WordSeed33); err != nil {
		t.Fatal(err)
	}
	check("quit, a wallet open", true, values.StrClosingWallet, 0)
	check("start, a wallet open", false, values.StrOpeningWallet, 2)
}
