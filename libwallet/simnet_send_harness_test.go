//go:build simnetharness

package libwallet_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/big"
	"testing"

	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrec/secp256k1"
	"github.com/monetarium/monetarium-node/dcrec/secp256k1/ecdsa"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/sign"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

const ska1 = cointype.CoinType(1)

// emitSKA mines past SKA1's emission and returns a payer of its coins. Simnet
// has the emission key (3) and the key of the address it pays in its source.
// The payer leaves the mining to its caller.
func (n *tNode) emitSKA(t *testing.T, voter *tVoter) (pay func(addr, atoms string)) {
	t.Helper()
	conf := tParams.SKACoins[ska1]
	voter.mineTo(t, n, int32(conf.EmissionHeight)+1)

	key := secp256k1.PrivKeyFromBytes([]byte{3})
	to, err := stdaddr.DecodeAddress(conf.EmissionAddresses[0], tParams)
	if err != nil {
		t.Fatal(err)
	}
	_, script := to.PaymentScript()
	tx := wire.NewMsgTx()
	tx.Expiry = uint32(int(conf.EmissionHeight) + int(conf.EmissionWindow))
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: math.MaxUint32}, Sequence: math.MaxUint32,
		BlockHeight: wire.NullBlockHeight, BlockIndex: wire.NullBlockIndex, ValueIn: wire.NullValueIn})
	tx.AddTxOut(&wire.TxOut{SKAValue: conf.EmissionAmounts[0], CoinType: ska1, PkScript: script})
	// The authorization signs the transaction without its input script, and
	// goes into that script.
	const nonce = 1
	le := binary.LittleEndian
	height := uint64(n.height())
	prefix, err := tx.BytesPrefix()
	if err != nil {
		t.Fatal(err)
	}
	txHash := sha256.Sum256(prefix)
	msg := le.AppendUint32([]byte("SKA-EMIT-V2"), uint32(tParams.Net))
	msg = le.AppendUint64(append(msg, byte(ska1)), nonce)
	msg = append(le.AppendUint64(msg, height), txHash[:]...)
	digest := sha256.Sum256(msg)
	sig := ecdsa.Sign(key, digest[:]).Serialize()
	amount := conf.EmissionAmounts[0].Bytes()
	auth := le.AppendUint64([]byte{1, 'S', 'K', 'A', 3}, nonce)
	auth = append(append(auth, byte(ska1), byte(len(amount))), amount...)
	auth = append(le.AppendUint64(auth, height), key.PubKey().SerializeCompressed()...)
	tx.TxIn[0].SignatureScript = append(append(auth, byte(len(sig))), sig...)
	n.sendRaw(tx)
	voter.mineTo(t, n, n.height()+int32(tParams.CoinbaseMaturity)+4)

	wif, err := dcrutil.DecodeWIF("PsUQzmmSVH2Ry6tGp9NygLRdLAXsRGio9EV4B23sqdYHFer3j7Fhb", tParams.PrivateKeyID)
	if err != nil {
		t.Fatal(err)
	}
	coin, left := wire.OutPoint{Hash: tx.TxHash()}, conf.EmissionAmounts[0]
	return func(addr, atoms string) {
		t.Helper()
		amount, _ := new(big.Int).SetString(atoms, 10)
		to, err := stdaddr.DecodeAddress(addr, tParams)
		if err != nil {
			t.Fatal(err)
		}
		_, toScript := to.PaymentScript()
		in := wire.NewTxIn(&coin, 0, nil)
		in.SKAValueIn = left
		left = new(big.Int).Sub(left, new(big.Int).Add(amount, conf.MinRelayTxFee))
		tx := wire.NewMsgTx()
		tx.AddTxIn(in)
		tx.AddTxOut(&wire.TxOut{SKAValue: left, CoinType: ska1, PkScript: script})
		tx.AddTxOut(&wire.TxOut{SKAValue: amount, CoinType: ska1, PkScript: toScript})
		in.SignatureScript, err = sign.SignatureScript(tx, 0, script, txscript.SigHashAll, wif.PrivKey(), dcrec.STEcdsaSecp256k1, true)
		if err != nil {
			t.Fatal(err)
		}
		coin = wire.OutPoint{Hash: tx.TxHash()}
		n.sendRaw(tx)
	}
}

func (n *tNode) sendRaw(tx *wire.MsgTx) {
	n.t.Helper()
	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		n.t.Fatal(err)
	}
	n.mustCall("sendrawtransaction", hex.EncodeToString(buf.Bytes()))
}

// payee is an address of no wallet, and its script.
func payee(t *testing.T, i byte) (addr, script string) {
	t.Helper()
	a, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(bytes.Repeat([]byte{i}, 20), tParams)
	if err != nil {
		t.Fatal(err)
	}
	_, s := a.PaymentScript()
	return a.String(), hex.EncodeToString(s)
}

// broadcast sends w's draft, as the confirm dialog does.
func broadcast(w *dcr.Asset, pass string) (string, error) {
	send, err := w.PrepareBroadcast()
	if err != nil {
		return "", err
	}
	return send(pass, "")
}

// confirm is a send as the confirm dialog holds it.
func confirm(t *testing.T, w *dcr.Asset) func() (string, error) {
	t.Helper()
	send, err := w.PrepareBroadcast()
	if err != nil {
		t.Fatal(err)
	}
	return func() (string, error) { return send(tPass, "") }
}

// sent sends and returns the node's copy of the transaction: what each script
// is paid, in atoms of ct, and the fee on inputs of in atoms.
func (n *tNode) sent(t *testing.T, send func() (string, error), ct cointype.CoinType, in string) (tx *wire.MsgTx, paid map[string]string, fee string) {
	t.Helper()
	hash, err := send()
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if tx, err = n.heldTx(hash); err != nil {
		t.Fatalf("the node does not hold send %s: %v", hash, err)
	}
	paid = map[string]string{}
	left, _ := new(big.Int).SetString(in, 10)
	for _, out := range tx.TxOut {
		v := big.NewInt(out.Value)
		if ct.IsSKA() {
			v = out.SKAValue
		}
		if out.CoinType != ct || v == nil {
			t.Fatalf("send %s has an output in coin %d, want %d", hash, out.CoinType, ct)
		}
		paid[hex.EncodeToString(out.PkScript)] = v.String()
		left.Sub(left, v)
	}
	return tx, paid, left.String()
}

func feeAtoms(fee *sharedW.Amount) string {
	if fee.UnitValueBig != "" {
		return fee.UnitValueBig
	}
	return big.NewInt(fee.UnitValue).String()
}

// sendCase is one coin's sends, from coins of in atoms each.
type sendCase struct {
	ct        cointype.CoinType
	in, twice string
	pay       [2]string
	rate      string // ten times the network's
	fund      func()
	mine      func(blocks int)
}

func (c sendCase) author(t *testing.T, w *dcr.Asset, utxos []*sharedW.UnspentOutput) {
	t.Helper()
	if err := w.NewUnsignedTx(0, utxos); err != nil {
		t.Fatal(err)
	}
	if err := w.SetTxCoinType(c.ct); err != nil {
		t.Fatal(err)
	}
}

func (c sendCase) add(t *testing.T, w *dcr.Asset, id int, sendMax bool) {
	t.Helper()
	addr, _ := payee(t, byte(id+1))
	v, _ := new(big.Int).SetString(c.pay[id], 10)
	atoms, bigAtoms := int64(math.MaxInt64), c.pay[id]
	if v.IsInt64() {
		atoms, bigAtoms = v.Int64(), ""
	}
	if err := w.AddSendDestinationBig(id, addr, atoms, bigAtoms, sendMax, false); err != nil {
		t.Fatal(err)
	}
}

func (c sendCase) estimate(t *testing.T, w *dcr.Asset) string {
	t.Helper()
	est, err := w.EstimateFeeAndSize()
	if err != nil {
		t.Fatal(err)
	}
	return feeAtoms(est.Fee)
}

// TestSimnetSendConfirmed: the node gets what was confirmed, whatever happens
// to the draft and to the wallet's coins between the confirmation and the send.
func TestSimnetSendConfirmed(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.CoinbaseMaturity) + 4)
	testSendConfirmed(t, n, func(w *dcr.Asset) sendCase {
		return sendCase{in: "100000000", twice: "200000000", pay: [2]string{"10000000", "20000000"}, rate: "100000",
			fund: func() { n.fund(t, w, 1e8, 0) }, mine: n.mine}
	})
}

// TestSimnetSendConfirmedSKA is TestSimnetSendConfirmed in SKA1.
func TestSimnetSendConfirmedSKA(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.CoinbaseMaturity) + 4)
	voter := newVoter(t, n)
	paySKA := n.emitSKA(t, voter)
	// Past stake validation height only the voter mines: a block without its
	// tickets can leave the node waiting for votes.
	mine := func(blocks int) { voter.mineTo(t, n, n.height()+int32(blocks)) }
	testSendConfirmed(t, n, func(w *dcr.Asset) sendCase {
		return sendCase{ct: ska1, in: "100000000000000000000", twice: "200000000000000000000",
			pay: [2]string{"10000000000000000001", "20000000000000000002"}, rate: "40000000000000000000",
			fund: func() {
				n.pay(address(t, w), 1e8, 0) // a draft just begun is in VAR
				paySKA(address(t, w), "100000000000000000000")
				mine(int(w.RequiredConfirmations()) + 1)
				n.syncedTo(t, w)
			}, mine: mine}
	})
}

func testSendConfirmed(t *testing.T, n *tNode, newCase func(w *dcr.Asset) sendCase) {
	_, script0 := payee(t, 1)
	_, script1 := payee(t, 2)
	start := func(t *testing.T) (*dcr.Asset, sendCase) {
		w := newSkarbWallet(t, n)
		c := newCase(w)
		c.fund()
		return w, c
	}

	t.Run("rebuilt draft", func(t *testing.T) {
		w, c := start(t)
		for _, stop := range []int{0, 1} { // payments of the rebuilt draft
			if stop == 1 {
				c.fund()
			}
			coins, err := w.UnspentOutputs(0)
			if err != nil {
				t.Fatal(err)
			}
			picked := coins[:0]
			for _, u := range coins {
				if u.CoinType == uint8(c.ct) && u.Confirmations > 0 {
					picked = append(picked, u)
				}
			}
			picked = picked[len(picked)-1:]
			in := picked[0].SKAAmountAtoms
			if !c.ct.IsSKA() {
				in = big.NewInt(picked[0].Amount.ToInt()).String()
			}
			c.author(t, w, picked)
			rate, _ := new(big.Int).SetString(c.rate, 10)
			if err := w.SetFeeRateOverride(cointype.NewSKAAmount(rate)); err != nil {
				t.Fatal(err)
			}
			c.add(t, w, 0, false)
			c.add(t, w, 1, false)
			fee := c.estimate(t, w)
			send := confirm(t, w)
			if err := w.NewUnsignedTx(0, nil); err != nil {
				t.Fatal(err)
			}
			if stop == 1 {
				if err := w.SetTxCoinType(c.ct); err != nil {
					t.Fatal(err)
				}
				c.add(t, w, 0, false)
			}
			_, paid, gotFee := n.sent(t, send, c.ct, in)
			if paid[script0] != c.pay[0] || paid[script1] != c.pay[1] || gotFee != fee {
				t.Errorf("rebuilt with %d payments: paid %q and %q for a fee of %s, want %q for %s",
					stop, paid[script0], paid[script1], gotFee, c.pay, fee)
			}
			c.mine(int(w.RequiredConfirmations()) + 1)
			n.syncedTo(t, w)
		}
	})

	t.Run("Max and a coin that arrives", func(t *testing.T) {
		w, c := start(t)
		c.author(t, w, nil)
		c.add(t, w, 0, true)
		fee := c.estimate(t, w)
		send := confirm(t, w)
		c.fund()
		tx, paid, gotFee := n.sent(t, send, c.ct, c.in)
		if len(tx.TxIn) != 1 || gotFee != fee {
			t.Errorf("Max of one coin spends %d, for a fee of %s, want 1 for %s: paid %q", len(tx.TxIn), gotFee, fee, paid[script0])
		}
	})

	t.Run("Max besides a payment", func(t *testing.T) {
		w, c := start(t)
		c.fund()
		c.author(t, w, nil)
		c.add(t, w, 0, false)
		c.add(t, w, 1, true)
		fee := c.estimate(t, w)
		tx, paid, gotFee := n.sent(t, confirm(t, w), c.ct, c.twice)
		if len(tx.TxIn) != 2 || len(tx.TxOut) != 2 || paid[script0] != c.pay[0] || gotFee != fee {
			t.Errorf("%d inputs and %d outputs, paid %q and %q for a fee of %s, want 2 and 2, %q and the rest for %s",
				len(tx.TxIn), len(tx.TxOut), paid[script0], paid[script1], gotFee, c.pay[0], fee)
		}
	})

	t.Run("picked coin spent and mined", func(t *testing.T) {
		w, c := start(t)
		coins, err := w.UnspentOutputs(0)
		if err != nil {
			t.Fatal(err)
		}
		var picked []*sharedW.UnspentOutput
		for _, u := range coins {
			if u.CoinType == uint8(c.ct) {
				picked = append(picked, u)
			}
		}
		c.author(t, w, picked)
		c.add(t, w, 0, false)
		hash, err := confirm(t, w)()
		if err != nil {
			t.Fatal(err)
		}
		c.author(t, w, picked) // the page keeps the pick after a send
		c.add(t, w, 1, false)
		again := confirm(t, w)
		c.mine(2)
		minedIn(t, w, hash)
		got, err := again()
		if err == nil || err.Error() != utils.ErrCoinInUse {
			_, held := n.heldTx(got)
			t.Errorf("send of a coin a mined send spent: %q, %v, want %s; the node's copy: %v", got, err, utils.ErrCoinInUse, held)
		}
	})
}
