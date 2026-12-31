package dcr

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"testing"
	"time"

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

// sendGuard records what a send is said to take, and from where.
type sendGuard struct {
	TradingGuard
	account uint32
	ct      cointype.CoinType
	atoms   int64
	then    func() // runs before the guard answers, if set
}

func (g *sendGuard) CheckSend(account uint32, ct cointype.CoinType, atoms int64) error {
	g.account, g.ct, g.atoms = account, ct, atoms
	if g.then != nil {
		g.then()
	}
	return nil
}

// TestSendTellsGuard: the trading guard hears the source account, the coin and,
// in VAR, what leaves the wallet, the same at each try: a try refused for its
// passphrase has moved the change to another place among the outputs.
func TestSendTellsGuard(t *testing.T) {
	for i, c := range draftCases {
		t.Run(c.name, func(t *testing.T) {
			asset, _ := newSendAsset(t)
			account, err := asset.CreateNewAccount("savings", sendPass)
			if err != nil {
				t.Fatal(err)
			}
			guard := new(sendGuard)
			asset.SetTradingGuard(guard)
			addrs, _ := payees(t, asset, 2)
			c.author(t, asset, coins(t, asset, c.ct, c.in), addrs, 4)
			asset.TxAuthoredInfo.sourceAccountNumber = uint32(account)
			est, err := asset.EstimateFeeAndSize()
			if err != nil {
				t.Fatal(err)
			}
			want := sendGuard{account: uint32(account), ct: c.ct}
			if c.ct.IsVAR() {
				want.atoms = atoms(c.pay[0]).Int64() + atoms(c.pay[1]).Int64() + est.Fee.UnitValue
			}
			send, err := asset.PrepareBroadcast()
			if err != nil {
				t.Fatal(err)
			}
			// The page rebuilds its draft for the first account and the other coin.
			other := draftCases[1-i]
			other.author(t, asset, coins(t, asset, other.ct, other.in), addrs, 4)
			if _, err := asset.EstimateFeeAndSize(); err != nil {
				t.Fatal(err)
			}
			for try := range 15 { // the change is first after one try in three
				*guard = sendGuard{}
				if _, err := send("wrong", ""); err == nil {
					t.Fatal("sent with a wrong passphrase")
				}
				if guard.account != want.account || guard.ct != want.ct || guard.atoms != want.atoms {
					t.Fatalf("try %d: the guard is told %+v, want %+v", try, *guard, want)
				}
			}
		})
	}
}

// TestSendRefusesCoinLockedByGuard: a coin that is locked while the guard is
// asked, as for an order, is refused, stays locked, and the send's other coin
// is free again.
func TestSendRefusesCoinLockedByGuard(t *testing.T) {
	c := draftCases[0]
	asset, n := newSendAsset(t)
	asset.SaveUserConfigValue(sharedW.SpendUnconfirmedConfigKey, true) // the test's coins are not mined
	coins(t, asset, c.ct, c.in, c.in)
	addrs, _ := payees(t, asset, 1)
	c.author(t, asset, nil, addrs, 2)
	if err := asset.AddSendDestination(0, addrs[0], 0, true); err != nil {
		t.Fatal(err)
	}
	send := prepareSend(t, asset)
	in := asset.TxAuthoredInfo.unsignedTx.Tx.TxIn
	if len(in) != 2 {
		t.Fatalf("%d inputs, want 2", len(in))
	}
	first, second := in[0].PreviousOutPoint, in[1].PreviousOutPoint
	dcrw := asset.Internal().DCR
	asset.SetTradingGuard(&sendGuard{then: func() { dcrw.LockOutpoint(&second.Hash, second.Index) }})
	if _, err := send(); err == nil || err.Error() != utils.ErrChosenCoinInUse || len(n.published) != 0 {
		t.Errorf("%v, sent %d, want %s and nothing sent", err, len(n.published), utils.ErrChosenCoinInUse)
	}
	if dcrw.LockedOutpoint(&first.Hash, first.Index) || !dcrw.LockedOutpoint(&second.Hash, second.Index) {
		t.Error("want the first coin free and the second one locked")
	}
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
				coin, err := parseOutPoint(utxos[0])
				if err != nil {
					t.Fatal(err)
				}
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
				// The send is the transaction estimated, not one built since.
				asset.Internal().DCR.LockOutpoint(&coin.Hash, coin.Index)
				send := prepareSend(t, asset)
				asset.Internal().DCR.UnlockOutpoint(&coin.Hash, coin.Index)
				if _, err := send(); err != nil {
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
			// The page's draft has the other kind of selection by now.
			if picked {
				c.author(t, asset, nil, addrs, 4)
			} else {
				c.author(t, asset, coins(t, asset, 1, "5000000000"), addrs, 1)
			}
			// The guard would refuse the send for its amount, as the locked
			// coin is not in its available VAR.
			guard := new(sendGuard)
			asset.SetTradingGuard(guard)
			asset.Internal().DCR.LockOutpoint(&coin.Hash, coin.Index)
			if _, err := send(); err == nil || err.Error() != want {
				t.Errorf("send of a locked coin: %v, want %s", err, want)
			}
			if len(n.published) != 0 || guard.atoms != 0 {
				t.Errorf("%d published, the guard is asked for %d, want neither", len(n.published), guard.atoms)
			}
			// The same confirmation goes through once the coin is free.
			asset.Internal().DCR.UnlockOutpoint(&coin.Hash, coin.Index)
			if _, err := send(); err != nil {
				t.Errorf("send once the coin is free: %v", err)
			}
			// A second one pays nobody again: it is refused, or is the same
			// transaction if its change comes to the same place.
			if hash, err := send(); err == nil && hash != n.published[0].TxHash().String() || err != nil && err.Error() != want {
				t.Errorf("second send: %q, %v, want %s", hash, err, want)
			}
		})
	}
}

// TestSendLabel: a send's label is saved. A send that is out is reported as sent
// if it cannot be: told that it failed, the user would pay again.
func TestSendLabel(t *testing.T) {
	c := draftCases[0]
	asset, _ := newSendAsset(t)
	addrs, _ := payees(t, asset, 2)
	c.author(t, asset, coins(t, asset, c.ct, c.in), addrs, 4)
	send, err := asset.PrepareBroadcast()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := send(sendPass, "rent")
	if err != nil {
		t.Fatal(err)
	}
	var saved sharedW.Transaction
	if err := asset.GetWalletDataDb().FindOne("Hash", hash, &saved); err != nil || saved.Label != "rent" {
		t.Errorf("label %q, %v, want rent", saved.Label, err)
	}

	asset, n := newSendAsset(t)
	c.author(t, asset, coins(t, asset, c.ct, c.in), addrs, 4)
	if send, err = asset.PrepareBroadcast(); err != nil {
		t.Fatal(err)
	}
	n.then = func() { asset.GetWalletDataDb().Close() }
	hash, err = send(sendPass, "rent")
	if err != nil || len(n.published) != 1 || hash != n.published[0].TxHash().String() {
		t.Errorf("sent %d, reported %q, %v", len(n.published), hash, err)
	}
}

// endingBackend is a sync whose lost peer never takes a transaction.
type endingBackend struct {
	publishBackend
	publishing, done chan struct{}
}

func (b *endingBackend) PublishTransactions(ctx context.Context, _ ...*wire.MsgTx) error {
	close(b.publishing)
	<-ctx.Done()
	return ctx.Err()
}

func (b *endingBackend) Done() <-chan struct{} { return b.done }

// TestSendEndsWithSync: a send still publishing when its sync ends fails then and
// is dropped. The next sync would send it, after the user was told it failed.
func TestSendEndsWithSync(t *testing.T) {
	for _, c := range draftCases {
		t.Run(c.name, func(t *testing.T) {
			asset := newUnlockableAsset(t, sendPass)
			n := &endingBackend{publishing: make(chan struct{}), done: make(chan struct{})}
			asset.Internal().DCR.SetNetworkBackend(n)
			addrs, _ := payees(t, asset, 2)
			c.author(t, asset, coins(t, asset, c.ct, c.in), addrs, 4)
			send := prepareSend(t, asset)
			sent := make(chan error, 1)
			go func() {
				_, err := send()
				sent <- err
			}()
			select {
			case <-n.publishing:
			case err := <-sent:
				t.Fatalf("state not reached: the send ended before its publish: %v", err)
			}
			unmined := func() int {
				txs, err := asset.Internal().DCR.UnminedTransactions(context.Background())
				if err != nil {
					t.Error(err)
				}
				return len(txs)
			}
			if got := unmined(); got != 2 { // the coins' and the send
				t.Fatalf("state not reached: %d transactions recorded, want 2", got)
			}
			close(n.done)
			select {
			case err := <-sent:
				if err == nil {
					t.Error("a send that no peer took is told as sent")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the send goes on after its sync")
			}
			if got := unmined(); got != 1 {
				t.Errorf("%d transactions recorded after the failed send, want the coins' alone", got)
			}
		})
	}
}

// TestSendOnNewSync: a send whose sync ended before the publish goes out on the
// one that runs then, or, with none, is not recorded.
func TestSendOnNewSync(t *testing.T) {
	for _, c := range draftCases {
		t.Run(c.name, func(t *testing.T) {
			for _, on := range []bool{true, false} {
				asset, old := newSendAsset(t)
				dcrw := asset.Internal().DCR
				addrs, _ := payees(t, asset, 2)
				c.author(t, asset, coins(t, asset, c.ct, c.in), addrs, 4)
				next := new(publishBackend)
				asset.SetTradingGuard(&sendGuard{then: func() {
					if dcrw.SetNetworkBackend(nil); on {
						dcrw.SetNetworkBackend(next)
					}
				}})
				if _, err := prepareSend(t, asset)(); (err == nil) != on {
					t.Errorf("a sync runs: %v, the send's error: %v", on, err)
				}
				if len(old.published) != 0 {
					t.Error("the send went to the ended sync")
				}
				if on && len(next.published) != 1 {
					t.Errorf("%d transactions on the new sync, want the send", len(next.published))
				}
			}
		})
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
