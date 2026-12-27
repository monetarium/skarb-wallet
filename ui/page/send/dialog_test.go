package send

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-wallet/wallet"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
)

// refusingBackend stands in for the network: it keeps the last transaction
// and takes none, so the wallet has its coins back for the next case.
type refusingBackend struct {
	wallet.OfflineNetworkBackend
	last *wire.MsgTx
}

func (b *refusingBackend) PublishTransactions(_ context.Context, txs ...*wire.MsgTx) error {
	b.last = txs[0]
	return errors.New("not taken")
}

func (b *refusingBackend) LoadTxFilter(context.Context, bool, []stdaddr.Address, []wire.OutPoint) error {
	return nil
}

// newChainWallet is a real wallet of a simnet chain on which SKA1 is emitted,
// with no network. mine adds a block of txs, and two empty ones.
func newChainWallet(t *testing.T) (w *dcr.Asset, n *refusingBackend, mine func(txs ...*wire.MsgTx)) {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	mgr, err := libwallet.NewAssetsManager(dir, filepath.Join(dir, "logs"), libutils.Simulation)
	must(err)
	t.Cleanup(mgr.Shutdown)
	a, err := mgr.CreateNewDCRWallet("w", "pass", sharedW.PassphraseTypePass, sharedW.WordSeed33)
	must(err)
	w, n = a.(*dcr.Asset), new(refusingBackend)
	ctx, dcrw := context.Background(), w.Internal().DCR
	dcrw.SetNetworkBackend(n)
	genesis, _ := dcrw.MainChainTip(ctx)
	_, filter, err := dcrw.CFilterV2(ctx, &genesis)
	must(err)
	extend := func(blocks int, txs []*wire.MsgTx) {
		t.Helper()
		prev, height := dcrw.MainChainTip(ctx)
		var chain []*wallet.BlockNode
		for i := range blocks {
			h := &wire.BlockHeader{Version: 1, PrevBlock: prev, Height: uint32(height) + uint32(i) + 1, VoteBits: 1,
				Timestamp: time.Unix(time.Now().Unix(), 0)}
			prev = h.BlockHash()
			hash := prev
			chain = append(chain, wallet.NewBlockNode(h, &hash, filter))
		}
		_, err := dcrw.ChainSwitch(ctx, new(wallet.SidechainForest), chain, map[chainhash.Hash][]*wire.MsgTx{*chain[0].Hash: txs})
		must(err)
	}
	extend(int(chaincfg.SimNetParams().SKACoins[1].EmissionHeight), nil)
	return w, n, func(txs ...*wire.MsgTx) { extend(3, txs) }
}

// payment pays the wallet a coin of each amount, in atoms of ct.
func payment(t *testing.T, w *dcr.Asset, ct cointype.CoinType, amounts ...string) *wire.MsgTx {
	t.Helper()
	addr, err := w.CurrentAddress(0)
	if err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx()
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.HashH([]byte(fmt.Sprint(ct, amounts)))}, 0, []byte{0}))
	for _, s := range amounts {
		out := &wire.TxOut{CoinType: ct, PkScript: scriptOf(t, addr)}
		if atoms := atoms(s); ct.IsSKA() {
			out.SKAValue = atoms
		} else {
			out.Value = atoms.Int64()
		}
		tx.AddTxOut(out)
	}
	return tx
}

func atoms(s string) *big.Int { a, _ := new(big.Int).SetString(s, 10); return a }

func scriptOf(t *testing.T, addr string) []byte {
	t.Helper()
	a, err := stdaddr.DecodeAddress(addr, chaincfg.SimNetParams())
	if err != nil {
		t.Fatal(err)
	}
	_, script := a.PaymentScript()
	return script
}

// to is an address of no wallet.
func to(t *testing.T, i int) string {
	t.Helper()
	h := make([]byte, 20)
	h[0] = byte(i + 1)
	a, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(h, chaincfg.SimNetParams())
	if err != nil {
		t.Fatal(err)
	}
	return a.String()
}

// TestUnconfirmedCoinKept: with "spend unconfirmed" on, an SKA coin whose
// balance is all unconfirmed stays the send's coin when the page is shown
// again. The amount typed in SKA stood for VAR after that.
func TestUnconfirmedCoinKept(t *testing.T) {
	w, _, mine := newChainWallet(t)
	mine(payment(t, w, 0, "1000000000"))
	w.SaveUserConfigValue(sharedW.SpendUnconfirmedConfigKey, true)
	tx := payment(t, w, 1, "10000000000000000000")
	if err := w.Internal().DCR.AddTransaction(context.Background(), tx, nil); err != nil {
		t.Fatal(err)
	}
	pg := newPage(t, w)
	pg.coinTypeDropdown.Setup(w, 1)
	pg.applyCoinType(1)
	pg.autoDefaultCoinTypeFromBalance()
	if ct := pg.coinTypeDropdown.Selected(); ct != 1 {
		t.Errorf("the send's coin is now %d, want 1", ct)
	}
	pg.showBalanceAfterSend()
	if want := dcr.FormatTxAmountBig("10000000000000000000", 0, 1); pg.balanceAfterSend != want {
		t.Errorf("balance after send %q, want %q", pg.balanceAfterSend, want)
	}
}

// TestDialogIsSent: whatever the page does under the confirm dialog, the
// transaction published is the one the dialog shows: the recipients, what each
// gets, the total, the fee, the balance left and the coin type.
func TestDialogIsSent(t *testing.T) {
	const max = "max"
	for _, coin := range []struct {
		ct    cointype.CoinType
		coins []string // the wallet's, in atoms
		rate  string   // ten times the network's
	}{
		{0, []string{"10000000000", "3000000000", "2000000000"}, "100000"},
		{1, []string{"100000000000000000000", "30000000000000000000", "20000000000000000001"}, "40000000000000000000"},
	} {
		w, n, mine := newChainWallet(t)
		mine(payment(t, w, coin.ct, coin.coins...))
		var unmined []string
		for _, c := range []struct {
			name        string
			amounts     []string // in coins
			rate        bool     // a fee rate of the user's
			subtractFee bool
			picked      int // coins picked by hand, 0 for none
			typedMax    bool
			unconfirmed bool // a coin not mined yet, spendable by the setting
		}{
			{name: "one", amounts: []string{"1.5"}},
			{name: "three", amounts: []string{"1.5", "2.00000001", "3"}},
			{name: "fee rate", amounts: []string{"1.5", "2"}, rate: true},
			{name: "fee from the amount", amounts: []string{"12"}, subtractFee: true},
			{name: "picked", amounts: []string{"1.5", "0.5"}, picked: 2},
			{name: "Max", amounts: []string{max}},
			{name: "Max, fee rate", amounts: []string{max}, rate: true},
			{name: "Max, fee from the amount", amounts: []string{max}, subtractFee: true},
			{name: "Max, picked", amounts: []string{max}, picked: 2},
			{name: "Max typed", amounts: []string{max}, typedMax: true},
			{name: "Max besides", amounts: []string{"1.5", max, "2"}},
			{name: "Max besides, fee rate", amounts: []string{max, "1.5"}, rate: true},
			{name: "Max besides, picked", amounts: []string{"1.5", max}, picked: 2},
			{name: "unconfirmed", amounts: []string{"160"}, unconfirmed: true},
			{name: "Max, unconfirmed", amounts: []string{max}, unconfirmed: true},
			{name: "Max besides, unconfirmed", amounts: []string{"1.5", max}, unconfirmed: true},
		} {
			t.Run(fmt.Sprintf("%s/%s", dcr.CoinSymbol(coin.ct), c.name), func(t *testing.T) {
				have := new(big.Int)
				if c.unconfirmed && unmined == nil {
					w.SaveUserConfigValue(sharedW.SpendUnconfirmedConfigKey, true)
					tx := payment(t, w, coin.ct, coin.coins[1])
					if err := w.Internal().DCR.AddTransaction(context.Background(), tx, nil); err != nil {
						t.Fatal(err)
					}
					unmined = coin.coins[1:2]
				}
				usable := slices.Concat(coin.coins, unmined)
				pg := newPage(t, w)
				pg.coinTypeDropdown.Setup(w, coin.ct)
				pg.applyCoinType(coin.ct)
				if c.rate {
					pg.feeRateOverride = cointype.NewSKAAmount(atoms(coin.rate))
				}
				pg.subtractFeeFromRecipient = c.subtractFee
				if c.picked > 0 {
					coins, err := w.UnspentOutputs(0)
					if err != nil {
						t.Fatal(err)
					}
					coins = slices.DeleteFunc(coins, func(u *sharedW.UnspentOutput) bool {
						return u.CoinType != uint8(coin.ct) || int(u.Vout) >= c.picked
					})
					pg.UpdateSelectedUTXOs(coins)
					usable = usable[:c.picked]
				}
				for _, s := range usable {
					have.Add(have, atoms(s))
				}
				var addrs []string
				for i, amount := range c.amounts {
					if i > 0 {
						pg.addRecipient()
					}
					rc := pg.recipients[i]
					addrs = append(addrs, to(t, i))
					rc.sendDestination.destinationAddressEditor.Editor.SetText(addrs[i])
					if rc.amount.SendMax = amount == max; !rc.amount.SendMax {
						rc.amount.amountEditor.Editor.SetText(amount)
					}
				}
				pg.validateAndConstructTx()
				if c.typedMax {
					pg.recipients[0].amount.SendMax = false
				}

				dialog := next(pg)
				if dialog == nil {
					t.Fatalf("no confirm dialog: %q", pg.recipients[0].amount.amountErrorText)
				}
				shown := *dialog.authoredTxData
				gets := map[string]string{} // by script
				total := new(big.Int)
				for i, rc := range pg.recipients {
					a, err := dcr.ParseAmountToAtomsBig(rc.amount.amountEditor.Editor.Text(), coin.ct)
					if err != nil {
						t.Fatal(err)
					}
					total.Add(total, a)
					gets[string(scriptOf(t, addrs[i]))] = a.String()
				}

				// The page rebuilds its draft for something else, and does not finish.
				pg.recipients[0].amount.SendMax = false
				pg.recipients[0].amount.amountEditor.Editor.SetText("0.7")
				pg.validateAndConstructTx()
				if err := w.NewUnsignedTx(0, nil); err != nil {
					t.Fatal(err)
				}
				n.last = nil
				if _, err := dialog.broadcast("pass", ""); n.last == nil {
					t.Fatalf("nothing sent: %v", err)
				}

				spent, fee, paid := new(big.Int), new(big.Int), map[string]string{}
				for _, in := range n.last.TxIn {
					value := big.NewInt(in.ValueIn)
					if coin.ct.IsSKA() {
						value = in.SKAValueIn
					}
					spent.Add(spent, value)
					fee.Add(fee, value)
				}
				for _, out := range n.last.TxOut {
					value := big.NewInt(out.Value)
					if coin.ct.IsSKA() {
						value = out.SKAValue
					}
					if out.CoinType != coin.ct {
						t.Fatalf("an output in coin %d", out.CoinType)
					}
					fee.Sub(fee, value)
					if gets[string(out.PkScript)] == "" { // the change
						spent.Sub(spent, value)
						continue
					}
					paid[string(out.PkScript)] = value.String()
				}
				if c.subtractFee {
					s := string(scriptOf(t, addrs[0]))
					gets[s] = new(big.Int).Sub(atoms(gets[s]), fee).String()
				}
				if !maps.Equal(paid, gets) {
					t.Errorf("paid %v, want %v", slices.Collect(maps.Values(paid)), slices.Collect(maps.Values(gets)))
				}
				if !slices.Equal(shown.destinationAddress, addrs) {
					t.Errorf("shown to %v, want %v", shown.destinationAddress, addrs)
				}
				format := func(a *big.Int) string { return dcr.FormatTxAmountBig(a.String(), 0, uint8(coin.ct)) }
				for _, row := range [][3]string{
					{"amount", shown.sendAmount, format(total)},
					{"fee", shown.txFee, format(fee)},
					{"total", shown.totalCost, format(spent)},
					{"balance after", shown.balanceAfterSend, format(have.Sub(have, spent))},
				} {
					if row[1] != row[2] {
						t.Errorf("%s shown %s, sent %s", row[0], row[1], row[2])
					}
				}
			})
		}
	}
}

// TestSendOfCoinSpentMeanwhile: a coin that a mined transaction has spent since
// Next is refused. Published, the send would be dropped by the network and
// shown as sent.
func TestSendOfCoinSpentMeanwhile(t *testing.T) {
	w, n, mine := newChainWallet(t)
	funding := payment(t, w, 0, "1000000000")
	mine(funding)
	pg := newPage(t, w)
	pg.recipients[0].sendDestination.destinationAddressEditor.Editor.SetText(to(t, 0))
	pg.recipients[0].amount.amountEditor.Editor.SetText("1")
	dialog := next(pg)
	if dialog == nil {
		t.Fatal("no confirm dialog")
	}
	spend := wire.NewMsgTx()
	spend.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: funding.TxHash()}, 1000000000, []byte{0}))
	spend.AddTxOut(wire.NewTxOut(999990000, scriptOf(t, to(t, 1))))
	mine(spend)
	if _, err := dialog.broadcast("pass", ""); err == nil || err.Error() != libutils.ErrChosenCoinInUse || n.last != nil {
		t.Errorf("%v, sent %v, want %s and nothing sent", err, n.last != nil, libutils.ErrChosenCoinInUse)
	}
}
