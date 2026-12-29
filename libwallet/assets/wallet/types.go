package wallet

import (
	"math/big"
	"time"

	"github.com/asdine/storm"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/hdkeychain"
	"github.com/monetarium/skarb-wallet/libwallet/assets/wallet/wordlist"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

type AssetAmount interface {
	// ToCoin returns an asset formatted amount in float64.
	ToCoin() float64
	// String returns an asset formatted amount in string.
	String() string
	// MulF64 multiplies an Amount by a floating point value.
	MulF64(f float64) AssetAmount
	// ToInt() returns the complete int64 value without formatting.
	ToInt() int64
}

// WConfig defines options for configuring wallet behaviour.
// This is a subset of the config used by dcrwallet.
type WConfig struct {
	// General
	GapLimit                uint32         // Allowed unused address gap between used addresses of accounts
	ManualTickets           bool           // Do not discover new tickets through network synchronization
	AllowHighFees           bool           // Do not perform high fee checks
	RelayFee                dcrutil.Amount // Transaction fee per kilobyte
	AccountGapLimit         int            // Allowed gap of unused accounts
	DisableCoinTypeUpgrades bool           // Never upgrade from legacy to SLIP0044 coin type keys

	// CSPP
	MixSplitLimit int // Connection limit to CoinShuffle++ server per change amount
}

// InitParams defines the basic parameters required to instantiate any
// wallet interface.
type InitParams struct {
	RootDir     string
	NetType     utils.NetworkType
	DB          *storm.DB
	DbDriver    string
	LogDir      string
	DEXTestAddr string
}

// AuthInfo defines the complete information required to either create a
// new wallet or restore an old wallet.
type AuthInfo struct {
	Name            string
	PrivatePass     string
	PrivatePassType int32
	WordSeedType    WordSeedType
	// UseLegacyHDCoinType (mainnet only): when true, keeps BIP44 coin type
	// 42 (Legacy). Default false promotes to official SLIP-0044 9508
	// (m/44'/9508'/…). Ignored on testnet (single HD path). Use legacy
	// only when recovering a mainnet wallet that already spent on 42.
	UseLegacyHDCoinType bool
}

type BlockInfo struct {
	Height    int32
	Timestamp int64
}

// FeeEstimate defines the fee estimate returned by the API.
type FeeEstimate struct {
	// Number of confirmed blocks that show the average fee rate represented below.
	ConfirmedBlocks int32
	// Feerate shows estimate fee rate in Sat/kvB or Lit/kvB.
	Feerate AssetAmount
}

type Amount struct {
	// UnitValue holds the base monetary unit value for a cryptocurrency.
	// The field is currently used for both BTC, LTC and DCR.
	// For Decred it holds the number of Atoms per DCR.
	// For Bitcoin it holds the number of satoshis per BTC.
	// For Litecoin it holds the number of litoshis per LTC.
	UnitValue int64
	// CoinValue holds the monetary amount counted in a cryptocurrency base
	// units, converted to a floating point value representing the amount
	// of said cryptocurrency.
	CoinValue float64
	// UnitValueBig is the lossless atom count as a decimal string. Populated
	// only when the value can or does exceed int64 (SKA fees on tx sizes
	// driven by big custom fee rates — a 1KB tx at the safety-cap 1000×
	// MinRelayTxFee for SKA crosses ~9.22e18 atoms easily). When set, UI
	// callers must prefer this field over UnitValue+CoinValue; the int64
	// field stays populated for compatibility but is clamped (typically
	// MaxInt64) and the float64 channel is meaningless past 2^53. Empty
	// for all VAR amounts and for SKA amounts that fit in int64.
	UnitValueBig string
}

type TxFeeAndSize struct {
	Fee                 *Amount
	Change              *Amount
	Spent               *big.Int // atoms that leave the wallet: the inputs less the change that comes back
	FeeRate             int64    // calculated in Sat/kvB or Lit/kvB
	EstimatedSignedSize int
}

type UnsignedTransaction struct {
	UnsignedTransaction       []byte
	EstimatedSignedSize       int
	ChangeIndex               int
	TotalOutputAmount         int64
	TotalPreviousOutputAmount int64
}

type Balance struct {
	// Fields common to all assets.
	Total          AssetAmount
	Spendable      AssetAmount
	ImmatureReward AssetAmount
	Locked         AssetAmount

	// DCR only fields
	ImmatureStakeGeneration AssetAmount
	LockedByTickets         AssetAmount
	VotingAuthority         AssetAmount
	UnConfirmed             AssetAmount
}

type Account struct {
	// DCR fields
	ExternalKeyCount int32
	InternalKeyCount int32
	ImportedKeyCount int32

	// BTC fields
	AccountProperties

	// Has some fields common to both BTC and DCR
	WalletID int
	Balance  *Balance
	Number   int32
	Name     string
}

type Accounts struct {
	Accounts           []*Account
	CurrentBlockHash   []byte
	CurrentBlockHeight int32
}

// AccountProperties contains properties associated with each account, such as
// the account name, number, and the nubmer of derived and imported keys.
type AccountProperties struct {
	// AccountNumber is the internal number used to reference the account.
	AccountNumber uint32

	// AccountName is the user-identifying name of the account.
	AccountName string

	// ExternalKeyCount is the number of internal keys that have been
	// derived for the account.
	ExternalKeyCount uint32

	// InternalKeyCount is the number of internal keys that have been
	// derived for the account.
	InternalKeyCount uint32

	// ImportedKeyCount is the number of imported keys found within the
	// account.
	ImportedKeyCount uint32

	// AccountPubKey is the account's public key that can be used to
	// derive any address relevant to said account.
	//
	// NOTE: This may be nil for imported accounts.
	AccountPubKey *hdkeychain.ExtendedKey

	// MasterKeyFingerprint represents the fingerprint of the root key
	// corresponding to the master public key (also known as the key with
	// derivation path m/). This may be required by some hardware wallets
	// for proper identification and signing.
	MasterKeyFingerprint uint32

	// KeyScope is the key scope the account belongs to.
	KeyScope KeyScope

	// IsWatchOnly indicates whether the is set up as watch-only, i.e., it
	// doesn't contain any private key information.
	IsWatchOnly bool

	// AddrSchema, if non-nil, specifies an address schema override for
	// address generation only applicable to the account.
	AddrSchema *ScopeAddrSchema
}

// KeyScope represents a restricted key scope from the primary root key within
// the HD chain. From the root manager (m/) we can create a nearly arbitrary
// number of ScopedKeyManagers of key derivation path: m/purpose'/cointype'.
// These scoped managers can then me managed indecently, as they house the
// encrypted cointype key and can derive any child keys from there on.
type KeyScope struct {
	// Purpose is the purpose of this key scope. This is the first child of
	// the master HD key.
	Purpose uint32

	// Coin is a value that represents the particular coin which is the
	// child of the purpose key. With this key, any accounts, or other
	// children can be derived at all.
	Coin uint32
}

// AddressType represents the various address types waddrmgr is currently able
// to generate, and maintain.
//
// NOTE: These MUST be stable as they're used for scope address schema
// recognition within the database.
type AddressType uint8

// ScopeAddrSchema is the address schema of a particular KeyScope. This will be
// persisted within the database, and will be consulted when deriving any keys
// for a particular scope to know how to encode the public keys as addresses.
type ScopeAddrSchema struct {
	// ExternalAddrType is the address type for all keys within branch 0.
	ExternalAddrType AddressType

	// InternalAddrType is the address type for all keys within branch 1
	// (change addresses).
	InternalAddrType AddressType
}

type PeerInfo struct {
	ID             int32  `json:"id"`
	Addr           string `json:"addr"`
	AddrLocal      string `json:"addr_local"`
	Services       string `json:"services"`
	Version        uint32 `json:"version"`
	SubVer         string `json:"sub_ver"`
	StartingHeight int64  `json:"starting_height"`
	BanScore       int32  `json:"ban_score"`
}

/** begin sync-related types */

type SyncProgressListener struct {
	OnSyncStarted                 func()
	OnPeerConnectedOrDisconnected func(numberOfConnectedPeers int32)
	OnCFiltersFetchProgress       func(cfiltersFetchProgress *CFiltersFetchProgressReport)
	OnHeadersFetchProgress        func(headersFetchProgress *HeadersFetchProgressReport)
	OnAddressDiscoveryProgress    func(addressDiscoveryProgress *AddressDiscoveryProgressReport)
	OnHeadersRescanProgress       func(headersRescanProgress *HeadersRescanProgressReport)
	OnSyncCompleted               func()
	OnSyncCanceled                func(willRestart bool)
	OnSyncEndedWithError          func(err error)
}

type GeneralSyncProgress struct {
	TotalSyncProgress  int32         `json:"totalSyncProgress"`
	TotalTimeRemaining time.Duration `json:"totalTimeRemainingSeconds"`
}

type CFiltersFetchProgressReport struct {
	*GeneralSyncProgress
	BeginFetchCFiltersTimeStamp time.Time
	CfiltersFetchTimeSpent      time.Duration
	TotalFetchedCFiltersCount   int32
	TotalCFiltersToFetch        int32 `json:"totalCFiltersToFetch"`
	CurrentCFilterHeight        int32 `json:"currentCFilterHeight"`
	CFiltersFetchProgress       int32 `json:"headersFetchProgress"`
}

type HeadersFetchProgressReport struct {
	*GeneralSyncProgress
	HeadersFetchTimeSpent time.Duration
	StartHeaderHeight     *int32
	TotalHeadersToFetch   int32 `json:"totalHeadersToFetch"`
	HeadersFetchProgress  int32 `json:"headersFetchProgress"`
}

type AddressDiscoveryProgressReport struct {
	*GeneralSyncProgress
	TotalDiscoveryTimeSpent  time.Duration
	AddressDiscoveryProgress int32 `json:"addressDiscoveryProgress"`
}

type HeadersRescanProgressReport struct {
	*GeneralSyncProgress
	TotalHeadersToScan  int32         `json:"totalHeadersToScan"`
	CurrentRescanHeight int32         `json:"currentRescanHeight"`
	RescanProgress      int32         `json:"rescanProgress"`
	RescanTimeRemaining time.Duration `json:"rescanTimeRemaining"`
	WalletID            int           `json:"walletID"`
}

/** end sync-related types */

/** begin tx-related types */

type TxAndBlockNotificationListener struct {
	OnTransaction          func(walletID int, transaction *Transaction)
	OnBlockAttached        func(walletID int, blockHeight int32)
	OnTransactionConfirmed func(walletID int, hash string, blockHeight int32)
}

type BlocksRescanProgressListener struct {
	OnBlocksRescanStarted  func(walletID int)
	OnBlocksRescanProgress func(*HeadersRescanProgressReport)
	OnBlocksRescanEnded    func(walletID int, err error)
}

// Transaction is used with storm for tx indexing operations.
// For faster queries, the `Hash`, `Type` and `Direction` fields are indexed.
type Transaction struct {
	Hash          string `storm:"id,unique" json:"hash"`
	Type          string `storm:"index" json:"type,omitempty"`
	Hex           string `json:"hex"`
	Timestamp     int64  `storm:"index" json:"timestamp"`
	BlockHeight   int32  `storm:"index" json:"block_height"`
	TicketSpender string `storm:"index" json:"ticket_spender,omitempty"` // (DCR Field)

	MixDenomination int64 `json:"mix_denom,omitempty"` // (DCR Field)
	MixCount        int32 `json:"mix_count,omitempty"` // (DCR Field)

	Version  int32  `json:"version"`
	LockTime int32  `json:"lock_time"`
	Expiry   int32  `json:"expiry,omitempty"` // (DCR Field)
	Fee      int64  `json:"fee"`
	FeeRate  int64  `json:"fee_rate"`
	Size     int    `json:"size"`
	Label    string `json:"label"`

	Direction int32       `storm:"index" json:"direction"`
	Amount    int64       `json:"amount"`
	Inputs    []*TxInput  `json:"inputs"`
	Outputs   []*TxOutput `json:"outputs"`

	// AmountAtoms / FeeAtoms carry the full-precision atom counts as decimal
	// strings; populated only for SKA transactions where the value can
	// exceed int64 (a single SKA UTXO can hold > 9.22 SKA, which already
	// overflows int64 atoms at 1e18/coin). VAR txs leave these empty and
	// the existing int64 fields above are exact. When non-empty, display
	// code MUST prefer these over Amount/Fee — otherwise the wallet shows
	// the clamped 9.223372036854775807 SKA1 row even for txs that moved
	// billions of SKA atoms.
	AmountAtoms string `json:"amount_atoms,omitempty"`
	FeeAtoms    string `json:"fee_atoms,omitempty"`

	// CoinType identifies which Monetarium asset moved in this transaction.
	// 0 = VAR; 1..255 = SKAn. All outputs share the same CoinType so this is
	// the asset of the transaction as a whole. Older databases that pre-date
	// the multi-coin patch will read back as 0 (VAR), which matches the
	// pre-fork behaviour for migrated rows.
	CoinType uint8 `storm:"index" json:"coin_type,omitempty"`

	// IsStakeFee marks a stake-fee distribution transaction (SSFee): the
	// payout that distributes the non-VAR (SKA) fee a ticket committed at
	// purchase time to the voters. Its consensus Type stays "Regular" (it is
	// not one of the VAR-only stake constructs), so this flag is the only way
	// to single it out. Computed at decode (stake.IsSSFee on the raw msgTx) —
	// no DB reindex needed; rows decoded before this field existed simply
	// read back false until next decode.
	IsStakeFee bool `json:"is_stake_fee,omitempty"`

	// StakeFeeKind distinguishes the two SSFee variants when IsStakeFee is
	// true: "SF" = staker fee (proof-of-stake side, distributed to voters),
	// "MF" = miner fee (proof-of-work side, paid to the miner). "" when the tx
	// is not a stake fee. Lets the Reward tab split PoW vs PoS. Computed at
	// decode via stake.HasSSFeeMarker on the raw msgTx — no DB reindex; rows
	// decoded before this field existed read back "" until next decode.
	StakeFeeKind string `json:"stake_fee_kind,omitempty"`

	// IsSplit persists the split classification (a Regular VAR spend whose
	// every input AND output sits on the default account — the ticket-funding
	// self-transfer shape) so the storm query layer can exclude the split
	// flood without decoding rows. Computed at decode from the same
	// Inputs/Outputs the live dcr.IsSplitTx check reads, so a stored true is
	// always confirmed by the in-memory refine; rows decoded before this
	// field existed read back false and are still excluded by that refine —
	// they just cost scan time until the next rescan re-saves them.
	IsSplit bool `json:"is_split,omitempty"`

	// Vote Info (DCR fields)
	VoteVersion    int32  `json:"vote_version,omitempty"`
	LastBlockValid bool   `json:"last_block_valid,omitempty"`
	VoteBits       string `json:"vote_bits,omitempty"`
	VoteReward     int64  `json:"vote_reward,omitempty"`
	// TicketSpentHash is the hash of the ticket-purchase tx this vote /
	// revocation refers to (empty for non-stake txs). The upstream tag was
	// `storm:"unique"` — that's a foot-gun: Storm v1 treats the empty
	// string as a value, so the SECOND tx with TicketSpentHash="" failed
	// the unique constraint and Storm fell back to writing a row that
	// contains nothing but the Hash. Net effect: every non-stake tx
	// beyond the first was lost from the Recent / Transactions list
	// (the row existed but had zero direction / amount / type, so it
	// was indistinguishable from a stub). Switched to `storm:"index"`
	// since the only callers (TicketHasVotedOrRevoked, TicketSpender in
	// transactions.go) use FindOne which works on plain indexes.
	TicketSpentHash    string `storm:"index" json:"ticket_spent_hash,omitempty"`
	// DaysToVoteOrRevoke is how many whole days the ticket lived from
	// purchase until it was spent (voted or revoked). It is elapsed
	// time, not days remaining until a vote.
	DaysToVoteOrRevoke int32 `json:"days_to_vote_revoke,omitempty"`
}

type TxInput struct {
	PreviousTransactionHash  string `json:"previous_transaction_hash"`
	PreviousTransactionIndex int32  `json:"previous_transaction_index"`
	PreviousOutpoint         string `json:"previous_outpoint"`
	Amount                   int64  `json:"amount"`
	AccountNumber            int32  `json:"account_number"`
	// SenderAddress is the P2PKH address whose pubkey signed this input,
	// derived from the sigScript at decode time. Used to populate the
	// "From" panel on received transactions where no other source of the
	// sender's address is available (SPV wallets don't store other users'
	// prior outputs). Empty string when the sigScript isn't a standard
	// P2PKH push pair (multisig, OP_RETURN spends, etc.).
	SenderAddress string `json:"sender_address,omitempty"`
	// AmountAtoms is the full-precision big.Int atom count as a decimal
	// string; populated only for SKA inputs whose value exceeds int64 or
	// for any SKA input when we want lossless display. Display code MUST
	// prefer it over Amount when present.
	AmountAtoms string `json:"amount_atoms,omitempty"`
}

type TxOutput struct {
	Index         int32  `json:"index"`
	Amount        int64  `json:"amount"`
	Version       int32  `json:"version,omitempty"` // (DCR Field)
	ScriptType    string `json:"script_type"`
	Address       string `json:"address"`
	Internal      bool   `json:"internal"`
	AccountNumber int32  `json:"account_number"`
	// CoinType identifies which Monetarium asset this output carries.
	// 0 = VAR; 1..255 = SKAn. All outputs in a single tx share the same
	// CoinType, so the tx-level CoinType is also derivable from outputs[0].
	CoinType uint8 `json:"coin_type,omitempty"`
	// AmountAtoms: see TxInput.AmountAtoms — same role for outputs.
	AmountAtoms string `json:"amount_atoms,omitempty"`
}

// TxInfoFromWallet contains tx data that relates to the querying wallet.
// This info is used with `DecodeTransaction` to compose the entire details of a transaction.
type TxInfoFromWallet struct {
	WalletID    int
	Hex         string
	Timestamp   int64
	BlockHeight int32
	Inputs      []*WInput
	Outputs     []*WOutput
}

type WInput struct {
	Index    int32 `json:"index"`
	AmountIn int64 `json:"amount_in"`
	// AmountInBig carries the lossless atom count for SKA inputs, sourced
	// from the wallet's own UTXO record (txSummary.MyInputs[i].
	// PreviousSKAAmount). The wallet always knows what it spent — even
	// before confirmation — so this is reliable in mempool. The wire-side
	// msgTx.TxIn[i].SKAValueIn lives in witness data and SPV relayers
	// frequently ship mempool txs in no-witness form, leaving SKAValueIn
	// nil. Without this field the big.Int direction classifier in
	// DecodeTransaction sees skaTotalWalletIn=0 for the sender, flips
	// out-in positive, and mis-classifies the outgoing tx as "Received"
	// of the change amount until the tx confirms and the block delivers
	// the full-witness form. Empty for VAR inputs and for SKA inputs
	// where the previous amount is genuinely unknown.
	AmountInBig string `json:"amount_in_big,omitempty"`
	*WAccount
}

type WOutput struct {
	Index     int32  `json:"index"`
	AmountOut int64  `json:"amount_out"`
	Internal  bool   `json:"internal"`
	Address   string `json:"address"`
	*WAccount
}

type WAccount struct {
	AccountNumber int32  `json:"account_number"`
	AccountName   string `json:"account_name"`
}

type TransactionDestination struct {
	// Shared fields.
	ID         int
	Address    string
	SendMax    bool
	UnitAmount int64

	// UnitAmountBig optionally carries the lossless atom count as a
	// decimal string for SKA flows where the destination amount exceeds
	// int64 (e.g. > ~9.22 SKA per output). Empty for VAR and for SKA
	// amounts that fit in int64 — those still use UnitAmount and the
	// existing fast paths. When non-empty, consumers MUST prefer it
	// over UnitAmount; the int64 channel above is left for backward
	// compat with legacy call sites that don't know about big.Int.
	UnitAmountBig string

	// SubtractFeeFromAmount, when true, makes the transaction fee come out
	// of THIS recipient's output instead of the sender's change (Bitcoin
	// Core "subtractfeefromamount" semantics). The recipient then receives
	// UnitAmount minus the fee, and the sender spends exactly UnitAmount in
	// inputs. Only meaningful on a non-SendMax destination. At most one
	// destination per transaction may set this.
	SubtractFeeFromAmount bool
}

type TransactionOverview struct {
	All         int
	Sent        int
	Received    int
	Transferred int
	Mixed       int
	Staking     int
	Coinbase    int
}

/** end tx-related types */

// ExchangeConfig defines configuration parameters for creating
// an exchange order.
type ExchangeConfig struct {
	SourceAsset      utils.AssetType
	DestinationAsset utils.AssetType

	SourceWalletID      int32
	DestinationWalletID int32

	SourceAccountNumber      int32
	DestinationAccountNumber int32
}

// UnspentOutput defines the unspent output parameters for coin selection.
type UnspentOutput struct {
	TxID          string
	Vout          uint32
	Address       string
	ScriptPubKey  string
	RedeemScript  string
	Amount        AssetAmount
	Confirmations int32
	Spendable     bool
	ReceiveTime   time.Time
	Tree          int8

	// CoinType identifies which Monetarium coin this UTXO belongs to
	// (0 = VAR, 1.. = SKAn). The legacy Amount/AssetAmount field carries
	// the VAR-shaped int64 atom count and is zero for SKA UTXOs by
	// upstream convention (TxOut.Value=0 for SKA, value lives in
	// TxOut.SKAValue *big.Int). Manual-coin-selection MUST filter on
	// this when the send page's coin-type dropdown is set to a SKA
	// coin — without it, the UTXO list shows every VAR UTXO regardless
	// of the asset the user is trying to send, and the SKA UTXOs
	// silently appear as "0 VAR" rows that can't satisfy the send.
	CoinType uint8

	// SKAAmountAtoms is the lossless decimal-string atom value for
	// SKA UTXOs (empty for VAR). Set when CoinType.IsSKA() is true.
	// FormatTxAmountBig(SKAAmountAtoms, Amount.ToInt(), CoinType)
	// dispatches correctly between the two channels.
	SKAAmountAtoms string
}

type WordSeedType int

const (
	NoneWordSeed WordSeedType = 0
	WordSeed12   WordSeedType = 12
	WordSeed24   WordSeedType = 24
	WordSeed33   WordSeedType = 33
)

func (s WordSeedType) ToInt() int {
	return int(s)
}

func (s WordSeedType) AllWords() []string {
	switch s {
	case WordSeed24, WordSeed12:
		return wordlist.BIP39WordList()
	case WordSeed33:
		return wordlist.PGPWordList()
	default:
		return []string{}
	}
}
