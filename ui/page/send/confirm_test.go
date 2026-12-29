package send

import (
	"errors"
	"maps"
	"math/big"
	"reflect"
	"testing"
	"time"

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
	"github.com/monetarium/skarb-wallet/ui/values"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// draftWallet is a wallet with one draft, as the real one has, and
// three accounts of 10 VAR. Any call not listed here panics.
type draftWallet struct {
	sharedW.Asset
	id    int              // its wallet ID less 1
	draft map[string]int64 // atoms by address
	fee   int64
	// added runs after each recipient the draft takes: the page is then in the
	// middle of building it.
	added func()
	// refuses is the error of beginning a draft, which leaves the last one.
	refuses error
	sent    chan map[string]int64
	// pass and label are those of the last send.
	pass, label string
	// listeners hear of transactions and blocks.
	listeners []*sharedW.TxAndBlockNotificationListener
}

func (w *draftWallet) GetAssetType() libutils.AssetType               { return libutils.DCRWalletAsset }
func (w *draftWallet) GetWalletID() int                               { return 1 + w.id }
func (w *draftWallet) GetWalletName() string                          { return "w" }
func (w *draftWallet) IsSynced() bool                                 { return true }
func (w *draftWallet) IsWatchingOnlyWallet() bool                     { return false }
func (w *draftWallet) IsAddressValid(string) bool                     { return true }
func (w *draftWallet) ReadBoolConfigValueForKey(string, bool) bool    { return false }
func (w *draftWallet) ReadInt32ConfigValueForKey(string, int32) int32 { return -1 }
func (w *draftWallet) ToAmount(v int64) sharedW.AssetAmount           { return dcr.Amount(v) }
func (w *draftWallet) CurrentAddress(int32) (string, error)           { return "", errors.New("no address") }
func (w *draftWallet) RemoveTxAndBlockNotificationListener(string)    {}
func (w *draftWallet) AddTxAndBlockNotificationListener(l *sharedW.TxAndBlockNotificationListener, _ string) error {
	w.listeners = append(w.listeners, l)
	return nil
}
func (w *draftWallet) GetAccount(n int32) (*sharedW.Account, error) {
	accounts, _ := w.GetAccountsRaw()
	return accounts.Accounts[n], nil
}
func (w *draftWallet) GetAccountsRaw() (*sharedW.Accounts, error) {
	var accounts []*sharedW.Account
	for i, name := range []string{"default", "savings", "third"} {
		accounts = append(accounts, &sharedW.Account{WalletID: 1 + w.id, Number: int32(i), Name: name,
			AccountProperties: sharedW.AccountProperties{AccountNumber: uint32(i), AccountName: name},
			Balance:           &sharedW.Balance{Total: dcr.Amount(10e8), Spendable: dcr.Amount(10e8)}})
	}
	return &sharedW.Accounts{Accounts: accounts}, nil
}
func (w *draftWallet) NewUnsignedTx(int32, []*sharedW.UnspentOutput) error {
	if w.refuses != nil {
		return w.refuses
	}
	w.draft = map[string]int64{}
	return nil
}
func (w *draftWallet) AddSendDestination(_ int, address string, atoms int64, _ bool) error {
	if address == "" {
		return errors.New("no address")
	}
	w.draft[address] = atoms
	if w.added != nil {
		w.added()
	}
	return nil
}
func (w *draftWallet) RemoveSendDestination(int) { delete(w.draft, "address 1") }
func (w *draftWallet) EstimateFeeAndSize() (*sharedW.TxFeeAndSize, error) {
	spent := w.fee
	for _, atoms := range w.draft {
		spent += atoms
	}
	return &sharedW.TxFeeAndSize{Fee: &sharedW.Amount{UnitValue: w.fee}, Spent: big.NewInt(spent)}, nil
}
func (w *draftWallet) PrepareBroadcast() (func(string, string) (string, error), error) {
	draft := maps.Clone(w.draft)
	return func(pass, label string) (string, error) {
		w.pass, w.label = pass, label
		w.sent <- draft
		return "hash", nil
	}, nil
}

// newPage is the send page of w, in an app that has the others too.
func newPage(t *testing.T, w sharedW.Asset, others ...sharedW.Asset) *Page {
	t.Helper()
	mgr := &libwallet.AssetsManager{Assets: new(libwallet.Assets)}
	mgr.Assets.DCR.Wallets = map[int]sharedW.Asset{w.GetWalletID(): w}
	for _, o := range others {
		mgr.Assets.DCR.Wallets[o.GetWalletID()] = o
	}
	pg := NewSendPage(&load.Load{
		AppInfo: &load.AppInfo{AssetsManager: mgr},
		Theme:   cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false),
		Printer: message.NewPrinter(language.English),
	}, w)
	pg.OnAttachedToNavigator(app.NewSimpleWindowNavigator(func() {}))
	return pg
}

// draftPage is the send page of w with amounts of VAR to "address 0", ...
func draftPage(t *testing.T, w *draftWallet, amounts ...string) *Page {
	t.Helper()
	pg := newPage(t, w)
	for len(pg.recipients) < len(amounts) {
		pg.addRecipient()
	}
	for i, amount := range amounts {
		pg.recipients[i].sendDestination.destinationAddressEditor.Editor.SetText("address " + string(rune('0'+i)))
		pg.recipients[i].amount.amountEditor.Editor.SetText(amount)
	}
	pg.validateAndConstructTx()
	return pg
}

func frame(pg *Page) { pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)}) }

// next clicks Next and returns the confirm dialog, nil if none opens.
func next(pg *Page) *sendConfirmModal {
	frame(pg)
	pg.nextButton.Click()
	frame(pg)
	return pg.confirmTxModal
}

// TestConfirmedSendKept: a new block refreshes the page under the confirm
// dialog, which rebuilds the draft. A send that starts in the middle of the
// rebuild has both recipients, and the dialog keeps its numbers.
func TestConfirmedSendKept(t *testing.T) {
	w := &draftWallet{fee: 1000, sent: make(chan map[string]int64, 1)}
	pg := draftPage(t, w, "1", "2")
	dialog := next(pg)
	if dialog == nil {
		t.Fatal("no confirm dialog")
	}
	shown := *dialog.authoredTxData
	dialog.passwordEditor.Editor.SetText("pass")
	dialog.txLabel = "rent"
	var sent map[string]int64
	w.fee = 2000
	w.added = func() {
		w.added = nil
		dialog.broadcastTransaction()
		select {
		case sent = <-w.sent:
		case <-time.After(10 * time.Second):
			t.Error("no send")
		}
	}
	pg.accountDropdown.RequestRefresh()
	frame(pg)
	if want := map[string]int64{"address 0": 1e8, "address 1": 2e8}; !maps.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
	if w.pass != "pass" || w.label != "rent" {
		t.Errorf("sent with passphrase %q and label %q", w.pass, w.label)
	}
	if !reflect.DeepEqual(*dialog.authoredTxData, shown) {
		t.Errorf("the open dialog went from %+v to %+v", shown, *dialog.authoredTxData)
	}
}

// TestConfirmAfterRecipientRemoved: the dialog shows what is sent once a
// recipient has been removed.
func TestConfirmAfterRecipientRemoved(t *testing.T) {
	pg := draftPage(t, &draftWallet{fee: 1000}, "1", "2")
	pg.removeRecipient(1)
	dialog := next(pg)
	if dialog == nil {
		t.Fatal("no confirm dialog")
	}
	if got, want := dialog.destinationAddress, []string{"address 0"}; !reflect.DeepEqual(got, want) || dialog.sendAmount != dcr.FormatTxAmount(1e8, 0) {
		t.Errorf("the dialog shows %s to %v, want 1 VAR to %v", dialog.sendAmount, got, want)
	}
}

// TestNoConfirmWithoutRecipient: a recipient the wallet does not take, here an
// account that gives no address, stops the send instead of being left out.
func TestNoConfirmWithoutRecipient(t *testing.T) {
	w := &draftWallet{fee: 1000}
	pg := draftPage(t, w, "1", "2")
	pg.recipients[1].sendDestination.accountSwitch.SetSelectedSegment(values.StrWallets)
	pg.validateAndConstructTx()
	if dialog := next(pg); dialog != nil {
		t.Errorf("the dialog opens on a draft of %v", w.draft)
	}
	if pg.recipients[1].amount.amountErrorText != values.String(values.StrInvalidAddress) {
		t.Errorf("the page says %q", pg.recipients[1].amount.amountErrorText)
	}
	if pg.totalCost != " - VAR" {
		t.Errorf("the page shows a total of %q", pg.totalCost)
	}
}

// TestNoConfirmOfLastDraft: a form the page cannot build a transaction from
// opens no dialog, though the wallet still has the last draft.
func TestNoConfirmOfLastDraft(t *testing.T) {
	for name, spoil := range map[string]func(pg *Page, w *draftWallet){
		"no draft":  func(_ *Page, w *draftWallet) { w.refuses = errors.New("refused") },
		"no amount": func(pg *Page, _ *draftWallet) { pg.recipients[0].amount.amountEditor.Editor.SetText("") },
		"no source": func(pg *Page, _ *draftWallet) { pg.accountDropdown.ResetAccount() },
	} {
		t.Run(name, func(t *testing.T) {
			w := &draftWallet{fee: 1000}
			pg := draftPage(t, w, "1")
			frame(pg)
			spoil(pg, w)
			pg.nextButton.Click()
			frame(pg)
			if pg.confirmTxModal != nil {
				t.Errorf("the dialog opens on a draft of %v", w.draft)
			}
			if pg.totalCost != " - VAR" {
				t.Errorf("the page shows a total of %q", pg.totalCost)
			}
		})
	}
}

// attachBlock lets pg hear of a new block of w and draw again.
func attachBlock(t *testing.T, pg *Page, w *draftWallet) {
	t.Helper()
	frame(pg) // the page starts to listen
	if len(w.listeners) == 0 {
		t.Fatal("no listener")
	}
	for _, l := range w.listeners {
		if l.OnBlockAttached != nil {
			l.OnBlockAttached(1, 1)
		}
	}
	frame(pg)
}

// TestSourceAccountKept: a new block leaves the source account the user picked,
// also if nothing has been built from it yet.
func TestSourceAccountKept(t *testing.T) {
	w := &draftWallet{}
	pg := draftPage(t, w)
	accounts, _ := w.GetAccountsRaw()
	pg.accountDropdown.Setup(w, accounts.Accounts[1])
	attachBlock(t, pg, w)
	if got := pg.accountDropdown.SelectedAccount().Name; got != "savings" {
		t.Errorf("the source account is %q after a block, want %q", got, "savings")
	}
}

// TestDestinationAccountKept: a new block leaves the own account the user picked
// to send to, in the wallet it is of. Picked as the source, it is replaced.
func TestDestinationAccountKept(t *testing.T) {
	for name, c := range map[string]struct {
		wallet int // the destination, 0 for the source's wallet
		source int // the source account picked after the destination
		want   string
	}{
		"same wallet":        {want: "third"},
		"other wallet":       {wallet: 1, want: "third"},
		"other wallet's own": {wallet: 1, source: 2, want: "third"},
		"now the source":     {source: 2, want: "default"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &draftWallet{}
			wallets := []*draftWallet{w, {id: 1}}
			pg := newPage(t, w, wallets[1])
			dst := pg.recipients[0].sendDestination
			dst.accountSwitch.SetSelectedSegment(values.StrWallets)
			dst.walletDropdown.SetSelectedWallet(wallets[c.wallet])
			accounts, _ := wallets[c.wallet].GetAccountsRaw()
			dst.accountDropdown.Setup(wallets[c.wallet], accounts.Accounts[2])
			accounts, _ = w.GetAccountsRaw()
			pg.accountDropdown.Setup(w, accounts.Accounts[c.source])
			check := func(when string) {
				t.Helper()
				if row := reflect.ValueOf(dst.walletDropdown).Elem().FieldByName("dropdown").Elem().FieldByName("selectedIndex").Int(); row != int64(c.wallet) {
					t.Errorf("%s: the form shows wallet %d, want %d", when, 1+row, 1+c.wallet)
				}
				if got := dst.accountDropdown.SelectedAccount(); got.Name != c.want || got.WalletID != 1+c.wallet || dst.walletDropdown.SelectedWallet().GetWalletID() != 1+c.wallet {
					t.Errorf("%s: sends to %q of wallet %d, with wallet %d selected; want %q of wallet %d", when,
						got.Name, got.WalletID, dst.walletDropdown.SelectedWallet().GetWalletID(), c.want, 1+c.wallet)
				}
			}
			check("before a block")
			attachBlock(t, pg, w)
			check("after a block")
			// The page tells the new selectors the coin of the send.
			pg.recipients[0].setCoinType(1)
			check("in SKA")
		})
	}
}
