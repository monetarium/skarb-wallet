//go:build !android && !ios

package libwallet

import (
	"errors"
	"slices"
	"strings"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/core"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// runningCore is the DEX client while it runs, nil while none runs. A client
// busy starting or stopping counts as none: stopCore holds the lock until the
// client exits, which a page must not wait on.
func (mgr *AssetsManager) runningCore() *core.Core {
	if !mgr.dex.mu.TryRLock() {
		return nil
	}
	defer mgr.dex.mu.RUnlock()
	return mgr.dex.core
}

// TradingCoins lists the coins of the Trading group's wallet pages, BTC and
// LTC: those core holds a wallet for while it runs, else every coin a turn-on
// creates a wallet for, whose pages then say that trading is not running.
func (mgr *AssetsManager) TradingCoins() []string {
	var walletState func(uint32) *core.WalletState
	if c := mgr.runningCore(); c != nil {
		walletState = mgr.dex.repair.listed(c.WalletState)
	}
	return tradingCoins(walletState)
}

// tradingCoins is TradingCoins with core's WalletState, nil with no core.
func tradingCoins(walletState func(uint32) *core.WalletState) []string {
	var coins []string
	for _, id := range nativeWallets {
		if walletState == nil || walletState(id) != nil {
			coins = append(coins, coinSymbol(id))
		}
	}
	return coins
}

// TradingRunning reports whether the DEX client runs: with trading on, it
// does not after "Continue without trading" or a failed start.
func (mgr *AssetsManager) TradingRunning() bool { return mgr.runningCore() != nil }

// coinID is the BIP ID of a coin of TradingCoins, false for any other.
func coinID(symbol string) (uint32, bool) {
	for _, id := range nativeWallets {
		if coinSymbol(id) == symbol {
			return id, true
		}
	}
	return 0, false
}

// coinCore is the running DEX client and the coin's ID.
func (mgr *AssetsManager) coinCore(symbol string) (*core.Core, uint32, error) {
	id, ok := coinID(symbol)
	if !ok {
		return nil, 0, ErrTradingNotAvailable
	}
	c := mgr.runningCore()
	if c == nil {
		return nil, 0, ErrTradingNotRunning
	}
	return c, id, nil
}

// TradingCoinWallet reads a coin's wallet from core: its balance and sync.
func (mgr *AssetsManager) TradingCoinWallet(symbol string) (*CoinWallet, error) {
	c, id, err := mgr.coinCore(symbol)
	if err != nil {
		return nil, err
	}
	return coinWallet(symbol, mgr.dex.repair.listed(c.WalletState)(id), func() (*core.WalletBalance, error) { return c.AssetBalance(id) })
}

// coinWallet maps core's wallet state and balance to CoinWallet; a wallet
// core does not hold is not running.
func coinWallet(symbol string, st *core.WalletState, balance func() (*core.WalletBalance, error)) (*CoinWallet, error) {
	if st == nil {
		return nil, ErrTradingNotRunning
	}
	if !st.Running { // the balance's read would open it, and hold the files a repair moves
		return nil, ErrTradingWalletNotOpened
	}
	bal, err := balance()
	if err != nil {
		return nil, err
	}
	w := &CoinWallet{
		Symbol:         symbol,
		OrderLocked:    bal.OrderLocked,
		ContractLocked: bal.ContractLocked,
		BondLocked:     bal.BondLocked,
		Synced:         st.Synced,
		Address:        st.Address,
	}
	if bal.Balance != nil {
		w.Available, w.Immature, w.Locked = bal.Available, bal.Immature, bal.Locked
		w.BondReserves = bal.BondReserves
	}
	if ss := st.SyncStatus; ss != nil {
		w.Blocks, w.TargetHeight = ss.Blocks, ss.TargetHeight
	}
	return w, nil
}

// TradingCoinNextAddress gets a new deposit address from the coin's wallet.
func (mgr *AssetsManager) TradingCoinNextAddress(symbol string) (string, error) {
	c, id, err := mgr.coinCore(symbol)
	if err != nil {
		return "", err
	}
	return c.NewDepositAddress(id)
}

// TradingCoinSendFee estimates a send's fee, in atoms, and gives the rate it is
// at, for TradingCoinSend. The rate is not for display: it can be 0, the
// wallet's fallback then being what both use. ErrTradingAmountTooSmall refuses
// an amount TradingCoinSend refuses, ErrTradingInsufficientFunds one the funds
// do not cover, bond reserves kept, and utils.ErrInvalidAddress an address the
// wallet does not take.
func (mgr *AssetsManager) TradingCoinSendFee(symbol, address string, atoms uint64, subtract bool) (fee, rate uint64, err error) {
	c, id, err := mgr.coinCore(symbol)
	if err != nil {
		return 0, 0, err
	}
	fee, rate, valid, err := c.EstimateSendTxFeeAndRate(address, id, atoms, subtract, false)
	if err != nil {
		return 0, 0, coreRefusal(err)
	}
	if !valid {
		return 0, 0, errors.New(utils.ErrInvalidAddress)
	}
	return fee, rate, nil
}

// TradingCoinSend sends atoms of the coin, the fee taken from them with
// subtract set, at the rate TradingCoinSendFee gave with the fee the user saw,
// even if the rate has moved since; the fee can still differ, if the wallet's
// coins have changed. Core checks the startup passphrase, its app password. It
// returns the transaction's ID. The send is refused with TradingCoinSendFee's
// errors, and with ErrTradingSwapUnsent.
func (mgr *AssetsManager) TradingCoinSend(symbol, address string, atoms uint64, subtract bool, rate uint64, startupPass string) (string, error) {
	c, id, err := mgr.coinCore(symbol)
	if err != nil {
		return "", err
	}
	if startupPass == "" { // core sends unchecked with no password
		return "", ErrStartupPassphraseRequired
	}
	if err := mgr.dex.repair.spendable(c, id); err != nil {
		return "", err
	}
	if valid, err := c.ValidateAddress(address, id); err != nil {
		return "", err
	} else if !valid {
		return "", errors.New(utils.ErrInvalidAddress)
	}
	coin, err := c.SendAtFeeRate([]byte(startupPass), id, atoms, address, subtract, rate)
	if err != nil {
		return "", coreRefusal(err)
	}
	return coin.TxID(), nil
}

// coreRefusal reads core's refusal of an amount too small to send as
// ErrTradingAmountTooSmall: dust, or a fee that takes all of it; and its
// refusal for funds as ErrTradingInsufficientFunds. The estimate and the send
// each refuse both.
func coreRefusal(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	// A broadcast's error carries a peer's reject in its own words: never
	// read as the amount, so a send a peer refused is not shown as one.
	if strings.Contains(msg, "sendrawtx error") {
		return err
	}
	// shortcut: matched by core's wording, as core has no error values for
	// these; "is dust", not a bare "dust" a path in another error may hold.
	if strings.Contains(msg, "is dust") || strings.Contains(msg, "leave nothing of") {
		return ErrTradingAmountTooSmall
	}
	// Funds short: the coin selection's own words, or its refusal to spend the
	// bond reserves, which the estimate keeps as the send does. Not the send's
	// whole "error funding transaction", which also wraps a wallet failure.
	if errors.Is(err, asset.ErrInsufficientBalance) || strings.Contains(msg, "not enough to cover requested funds") {
		return ErrTradingInsufficientFunds
	}
	return err
}

// received: the kinds of transaction that bring coins in.
var received = []asset.TransactionType{asset.Receive, asset.Redeem, asset.Refund, asset.RedeemBond}

// TradingCoinTxs reads up to n of the coin wallet's transactions, newest
// first: the newest with before empty, else those older than before's ID.
func (mgr *AssetsManager) TradingCoinTxs(symbol string, n int, before string) ([]CoinTx, error) {
	c, id, err := mgr.coinCore(symbol)
	if err != nil {
		return nil, err
	}
	return coinTxPage(func(n int, ref *string) ([]*asset.WalletTransaction, error) { return c.TxHistory(id, n, ref, true) }, n, before)
}

// coinTxPage reads a page of TradingCoinTxs from core's history.
func coinTxPage(history func(n int, ref *string) ([]*asset.WalletTransaction, error), n int, before string) ([]CoinTx, error) {
	var ref *string
	if before != "" {
		ref = &before
		n++ // core lists before's own transaction first
	}
	txs, err := history(n, ref)
	if err != nil {
		return nil, err
	}
	return coinTxs(txs, before), nil
}

// coinTxs maps core's transactions to CoinTx, leaving out before's own.
func coinTxs(txs []*asset.WalletTransaction, before string) []CoinTx {
	out := make([]CoinTx, 0, len(txs))
	for _, tx := range txs {
		if before != "" && tx.ID == before {
			continue
		}
		t := CoinTx{
			ID:       tx.ID,
			Received: slices.Contains(received, tx.Type),
			Atoms:    tx.Amount,
		}
		if tx.BlockNumber > 0 && tx.Timestamp > 0 {
			t.Time = time.Unix(int64(tx.Timestamp), 0)
		}
		out = append(out, t)
	}
	return out
}
