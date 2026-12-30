package page

import (
	"context"
	"image"
	"path/filepath"
	"testing"

	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/modal"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// TestShutdownPage: the page of a quit keeps the app's language and closes an
// open dialog, with no wallet loaded too.
func TestShutdownPage(t *testing.T) {
	dir := t.TempDir()
	mgr, err := libwallet.NewAssetsManager(dir, filepath.Join(dir, "logs"), libutils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	l := &load.Load{AppInfo: &load.AppInfo{AssetsManager: mgr}, Theme: cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)}
	t.Cleanup(func() { values.SetUserLanguage(values.DefaultLanguage) })
	values.SetUserLanguage(localizable.UKRAINIAN)
	want := values.String(values.StrClosingWallet)

	nav := app.NewSimpleWindowNavigator(func() {})
	nav.ShowModal(modal.NewCustomModal(l).Title("open"))
	nav.ClearStackAndDisplay(NewStartPage(context.Background(), l, true))
	if got := values.String(values.StrClosingWallet); got != want {
		t.Errorf("the shutdown page says %q, want the app's language: %q", got, want)
	}

	gtx := layout.Context{Ops: new(op.Ops), Constraints: layout.Exact(image.Pt(1200, 800))}
	nav.CurrentPage().Layout(gtx)
	if nav.TopModal() != nil {
		t.Error("a dialog stays over the shutdown page")
	}
}
