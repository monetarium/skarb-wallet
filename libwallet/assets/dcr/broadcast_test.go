package dcr

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"testing"

	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	w "github.com/monetarium/monetarium-wallet/wallet"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

const sendPass = "spending pass"

// publishBackend stands in for the network and keeps what is published.
type publishBackend struct {
	w.OfflineNetworkBackend
	published []*wire.MsgTx
	then      func() // runs after a publish, if set
}

func (b *publishBackend) PublishTransactions(_ context.Context, txs ...*wire.MsgTx) error {
	b.published = append(b.published, txs...)
	if b.then != nil {
		b.then()
	}
	return nil
}

func (b *publishBackend) LoadTxFilter(context.Context, bool, []stdaddr.Address, []wire.OutPoint) error {
	return nil
}

// newSendAsset makes a wallet that can sign and publish, to a network that
// takes everything.
func newSendAsset(t *testing.T) (*Asset, *publishBackend) {
	t.Helper()
	asset := newUnlockableAsset(t, sendPass)
	n := new(publishBackend)
	asset.Internal().DCR.SetNetworkBackend(n)
	return asset, n
}

// coins pays the wallet one transaction with an output of each amount, in
// atoms of ct, and returns them as the coin list would.
func coins(t *testing.T, asset *Asset, ct cointype.CoinType, amounts ...string) []*sharedW.UnspentOutput {
	t.Helper()
	addr, err := asset.CurrentAddress(0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := stdaddr.DecodeAddress(addr, asset.chainParams)
	if err != nil {
		t.Fatal(err)
	}
	_, script := a.PaymentScript()
	tx := wire.NewMsgTx()
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: [32]byte{1, byte(ct)}}, 0, []byte{0}))
	utxos := make([]*sharedW.UnspentOutput, len(amounts))
	for i, s := range amounts {
		atoms, _ := new(big.Int).SetString(s, 10)
		out := &wire.TxOut{CoinType: ct, PkScript: script}
		utxos[i] = &sharedW.UnspentOutput{Vout: uint32(i), Amount: Amount(0), ScriptPubKey: hex.EncodeToString(script), CoinType: uint8(ct)}
		if ct.IsSKA() {
			out.SKAValue, utxos[i].SKAAmountAtoms = atoms, s
		} else {
			out.Value, utxos[i].Amount = atoms.Int64(), Amount(atoms.Int64())
		}
		tx.AddTxOut(out)
	}
	for _, u := range utxos {
		u.TxID = tx.TxHash().String()
	}
	if err := asset.Internal().DCR.AddTransaction(context.Background(), tx, nil); err != nil {
		t.Fatal(err)
	}
	return utxos
}

// payees are addresses of no wallet, told apart by their scripts.
func payees(t *testing.T, asset *Asset, n int) (addrs, scripts []string) {
	t.Helper()
	for i := range n {
		a, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(bytes20(byte(i+1)), asset.chainParams)
		if err != nil {
			t.Fatal(err)
		}
		_, script := a.PaymentScript()
		addrs, scripts = append(addrs, a.String()), append(scripts, hex.EncodeToString(script))
	}
	return addrs, scripts
}

func bytes20(b byte) []byte { h := make([]byte, 20); h[0] = b; return h }

// value is an output's atoms, whichever coin it carries.
func value(out *wire.TxOut) *big.Int {
	if out.CoinType.IsSKA() {
		return out.SKAValue
	}
	return big.NewInt(out.Value)
}

// draftCase is one coin's send: a coin of in atoms, two payments, and a fee
// rate ten times the network's.
type draftCase struct {
	name  string
	ct    cointype.CoinType
	in    string
	pay   [2]string
	rate  string
	other string // a coin of the wallet's other coin type
}

var draftCases = []draftCase{
	{"VAR", cointype.CoinTypeVAR, "1000000000", [2]string{"100000000", "200000000"}, "100000", "50000000000000000000"},
	// Payments over int64: above about 9.22 SKA an amount has only its big form.
	{"SKA", cointype.CoinType(1), "100000000000000000000", [2]string{"10000000000000000001", "20000000000000000002"},
		"40000000000000000000", "5000000000"},
}

// author makes c's draft as the send page does, up to the given step: 0 is a
// draft just begun, 1 the coin type set, 2 the fee rate, 3 and 4 a payment each.
func (c draftCase) author(t *testing.T, asset *Asset, utxos []*sharedW.UnspentOutput, addrs []string, step int) {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	must(asset.NewUnsignedTx(0, utxos))
	if step >= 1 {
		must(asset.SetTxCoinType(c.ct))
	}
	if step >= 2 {
		rate, _ := new(big.Int).SetString(c.rate, 10)
		must(asset.SetFeeRateOverride(cointype.NewSKAAmount(rate)))
	}
	for i := 0; i < step-2; i++ {
		// An SKA amount over int64 comes with its int64 form clamped.
		atoms, big := int64(math.MaxInt64), c.pay[i]
		if c.ct.IsVAR() {
			atoms, _ = strconv.ParseInt(c.pay[i], 10, 64)
			big = ""
		}
		must(asset.AddSendDestinationBig(i, addrs[i], atoms, big, false, false))
	}
}

// TestSendKeepsDraft: once a send is confirmed, the page's rebuild of its
// draft, stopped at any step, changes nothing in what is published: both
// payments, the fee as it was estimated, one coin type.
func TestSendKeepsDraft(t *testing.T) {
	for _, c := range draftCases {
		for step, at := range []string{"begun", "coin type set", "fee rate set", "one payment", "both payments"} {
			t.Run(c.name+"/"+at, func(t *testing.T) {
				asset, n := newSendAsset(t)
				// A coin of the other type too: a draft just begun is in VAR.
				utxos := append(coins(t, asset, c.ct, c.in), coins(t, asset, 1-c.ct, c.other)...)
				addrs, scripts := payees(t, asset, 2)
				c.author(t, asset, utxos[:1], addrs, 4)
				est, err := asset.EstimateFeeAndSize()
				if err != nil {
					t.Fatal(err)
				}
				send := prepareSend(t, asset)
				c.author(t, asset, utxos, addrs, step)
				if _, err := send(); err != nil {
					t.Fatalf("send: %v", err)
				}
				tx := n.published[0]
				paid := map[string]string{}
				fee, _ := new(big.Int).SetString(c.in, 10)
				for _, out := range tx.TxOut {
					if out.CoinType != c.ct {
						t.Errorf("an output in coin %d, want %d", out.CoinType, c.ct)
						continue
					}
					paid[hex.EncodeToString(out.PkScript)] = value(out).String()
					fee.Sub(fee, value(out))
				}
				for i := range scripts {
					if paid[scripts[i]] != c.pay[i] {
						t.Errorf("payee %d gets %q, want %s", i, paid[scripts[i]], c.pay[i])
					}
				}
				want := est.Fee.UnitValueBig
				if c.ct.IsVAR() {
					want = big.NewInt(est.Fee.UnitValue).String()
				}
				if fee.String() != want {
					t.Errorf("fee %s, want the estimate %s", fee, want)
				}
			})
		}
	}
}

// TestSendWhileDraftRebuilt: a send reads nothing of the draft the page
// rebuilds meanwhile. The race detector is the check.
func TestSendWhileDraftRebuilt(t *testing.T) {
	c := draftCases[0]
	asset, _ := newSendAsset(t)
	utxos := coins(t, asset, c.ct, c.in)
	addrs, _ := payees(t, asset, 2)
	c.author(t, asset, utxos, addrs, 4)
	send := prepareSend(t, asset)
	done := make(chan error, 1)
	go func() { _, err := send(); done <- err }()
	for {
		c.author(t, asset, utxos, addrs, 4)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
	}
}

// sendGuard records the VAR a send is said to take.
type sendGuard struct {
	TradingGuard
	atoms int64
}

func (g *sendGuard) CheckSend(_ uint32, _ cointype.CoinType, atoms int64) error {
	g.atoms = atoms
	return nil
}

// TestMaxBesidesPayment: a Max recipient beside one with an amount takes what
// the amount and the fee leave, and both are paid. If too little is left for
// an output, the send is refused and not paid to the miners.
func TestMaxBesidesPayment(t *testing.T) {
	for _, c := range draftCases {
		for _, picked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/picked=%v", c.name, picked), func(t *testing.T) {
				asset, n := newSendAsset(t)
				guard := new(sendGuard)
				asset.SetTradingGuard(guard)
				asset.SaveUserConfigValue(sharedW.SpendUnconfirmedConfigKey, true) // the test's coins are not mined
				utxos := coins(t, asset, c.ct, c.in, c.in)
				if !picked {
					utxos = nil
				}
				addrs, scripts := payees(t, asset, 3)
				c.author(t, asset, utxos, addrs, 3)
				addMax := func(id int) {
					t.Helper()
					if err := asset.AddSendDestination(id, addrs[id], 0, true); err != nil {
						t.Fatal(err)
					}
				}
				addMax(1)
				est, err := asset.EstimateFeeAndSize()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := prepareSend(t, asset)(); err != nil {
					t.Fatal(err)
				}
				tx := n.published[0]
				if len(tx.TxOut) != 2 || len(tx.TxIn) != 2 {
					t.Fatalf("%d inputs and %d outputs, want 2 and 2", len(tx.TxIn), len(tx.TxOut))
				}
				paid := map[string]string{}
				for _, out := range tx.TxOut {
					paid[hex.EncodeToString(out.PkScript)] = value(out).String()
				}
				all := atoms(c.in)
				all.Add(all, all)
				fee := atoms(est.Fee.UnitValueBig)
				if c.ct.IsVAR() {
					fee = big.NewInt(est.Fee.UnitValue)
				}
				rest := new(big.Int).Sub(all, atoms(c.pay[0]))
				rest.Sub(rest, fee)
				if paid[scripts[0]] != c.pay[0] || paid[scripts[1]] != rest.String() {
					t.Errorf("paid %v, want %s and %s", paid, c.pay[0], rest)
				}
				if c.ct.IsVAR() && guard.atoms != all.Int64() {
					t.Errorf("the trading guard is told %d, want %s", guard.atoms, all)
				}
			})
		}
		t.Run(c.name+"/refused", func(t *testing.T) {
			asset, _ := newSendAsset(t)
			utxos := coins(t, asset, c.ct, c.in)
			addrs, _ := payees(t, asset, 3)
			c.author(t, asset, utxos, addrs, 3)
			if err := asset.AddSendDestination(1, addrs[1], 0, true); err != nil {
				t.Fatal(err)
			}
			est, err := asset.EstimateFeeAndSize()
			if err != nil {
				t.Fatal(err)
			}
			fee := est.Fee.UnitValueBig
			if c.ct.IsVAR() {
				fee = strconv.FormatInt(est.Fee.UnitValue, 10)
			}
			for _, rest := range []int64{0, 1} {
				// The amount leaves the Max recipient so many atoms.
				c.pay[0] = new(big.Int).Sub(atoms(c.in), new(big.Int).Add(atoms(fee), big.NewInt(rest))).String()
				c.author(t, asset, utxos, addrs, 3)
				if err := asset.AddSendDestination(1, addrs[1], 0, true); err != nil {
					t.Fatal(err)
				}
				if est, err := asset.EstimateFeeAndSize(); err == nil || err.Error() != utils.ErrInsufficientBalance {
					t.Errorf("%d atoms left for Max: %+v, %v, want %s", rest, est, err, utils.ErrInsufficientBalance)
				}
			}
			c.author(t, asset, utxos, addrs, 2)
			for id := range 2 {
				if err := asset.AddSendDestination(id, addrs[id], 0, true); err != nil {
					t.Fatal(err)
				}
			}
			if est, err := asset.EstimateFeeAndSize(); err == nil {
				t.Errorf("two Max recipients: %+v, want an error", est)
			}
		})
	}
}

func atoms(s string) *big.Int { a, _ := new(big.Int).SetString(s, 10); return a }

// TestSendRefusesLockedCoin: a coin locked after the send was confirmed is
// refused, and the wallet publishes nothing.
func TestSendRefusesLockedCoin(t *testing.T) {
	for want, picked := range map[string]bool{utils.ErrCoinInUse: true, utils.ErrChosenCoinInUse: false} {
		t.Run(want, func(t *testing.T) {
			c := draftCases[0]
			asset, n := newSendAsset(t)
			asset.SaveUserConfigValue(sharedW.SpendUnconfirmedConfigKey, true) // the test's coin is not mined
			addrs, _ := payees(t, asset, 2)
			utxos := coins(t, asset, c.ct, c.in)
			coin, err := parseOutPoint(utxos[0])
			if err != nil {
				t.Fatal(err)
			}
			if !picked {
				utxos = nil
			}
			c.author(t, asset, utxos, addrs, 4)
			send := prepareSend(t, asset)
			asset.Internal().DCR.LockOutpoint(&coin.Hash, coin.Index)
			if _, err := send(); err == nil || err.Error() != want {
				t.Errorf("send of a locked coin: %v, want %s", err, want)
			}
			if len(n.published) != 0 {
				t.Error("a transaction was published")
			}
			// The same confirmation goes through once the coin is free.
			asset.Internal().DCR.UnlockOutpoint(&coin.Hash, coin.Index)
			if _, err := send(); err != nil {
				t.Errorf("send once the coin is free: %v", err)
			}
		})
	}
}

// TestSendWithLabelNotSaved: a send that is out is reported as sent if its
// label cannot be saved: told that it failed, the user would pay again.
func TestSendWithLabelNotSaved(t *testing.T) {
	c := draftCases[0]
	asset, n := newSendAsset(t)
	addrs, _ := payees(t, asset, 2)
	c.author(t, asset, coins(t, asset, c.ct, c.in), addrs, 4)
	send, err := asset.PrepareBroadcast()
	if err != nil {
		t.Fatal(err)
	}
	n.then = func() { asset.GetWalletDataDb().Close() }
	hash, err := send(sendPass, "rent")
	if err != nil || len(n.published) != 1 || hash != n.published[0].TxHash().String() {
		t.Errorf("sent %d, reported %q, %v", len(n.published), hash, err)
	}
}

// TestSelectionSize: the size shown for picked coins is that of the
// transaction which sends them, in the coin's own output format.
func TestSelectionSize(t *testing.T) {
	for _, c := range draftCases {
		t.Run(c.name, func(t *testing.T) {
			asset, _ := newSendAsset(t)
			utxos := coins(t, asset, c.ct, c.in, c.in)
			addrs, _ := payees(t, asset, 2)
			c.pay[0] = c.pay[1] // in SKA as many bytes as the coins' sum
			c.author(t, asset, utxos, addrs, 3)
			est, err := asset.EstimateFeeAndSize()
			if err != nil {
				t.Fatal(err)
			}
			got, err := asset.ComputeTxSizeEstimation(addrs[0], utxos)
			if err != nil || got != est.EstimatedSignedSize {
				t.Errorf("%d bytes, %v, want %d", got, err, est.EstimatedSignedSize)
			}
		})
	}
}

// prepareSend is the send as the confirm dialog holds it.
func prepareSend(t *testing.T, asset *Asset) func() (string, error) {
	t.Helper()
	send, err := asset.PrepareBroadcast()
	if err != nil {
		t.Fatal(err)
	}
	return func() (string, error) { return send(sendPass, "") }
}
