package ipc

/// kimi-generated
import (
	"bytes"
	"context"

	"capnproto.org/go/capnp/v3"
	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/ipc/generated"
)

type BlockTemplate struct {
	template generated.BlockTemplate
	ctx      context.Context
	thread   generated.Thread
}

// CoinbaseTx contains the coinbase transaction fields set by Bitcoin Core's
// miner. Clients are expected to add their own outputs and typically expand the
// scriptSig.
type CoinbaseTx struct {
	// Version is the transaction version (nVersion).
	Version uint32

	// Sequence is nSequence for the only coinbase transaction input.
	Sequence uint32

	// ScriptSigPrefix must be placed at the beginning of the scriptSig. Clients
	// may append extra data as long as the overall scriptSig is at most 100
	// bytes, avoiding a bad-cb-length rejection.
	//
	// At heights <= 16, the BIP34 height push is only one byte long, so clients
	// must append at least one additional byte to meet the consensus minimum
	// scriptSig length of two bytes. The prefix is currently guaranteed to be
	// less than 8 bytes, but future soft forks could require longer prefixes.
	ScriptSigPrefix []byte

	// Witness is the first and only witness stack element of the coinbase
	// input. It is omitted for block templates without witness data.
	//
	// This is currently the BIP141 witness reserved value and can be chosen
	// arbitrarily by the node, but future soft forks may constrain it.
	Witness []byte

	// BlockRewardRemaining is the block subsidy plus fees, in satoshis, minus
	// any non-zero required outputs. Currently there are no non-zero required
	// outputs, so this is the entire block reward.
	BlockRewardRemaining int64

	// RequiredOutputs contains serialized outputs that must be included as the
	// last outputs in the coinbase transaction. Currently this is only the
	// witness commitment OP_RETURN, but future soft forks or custom mining
	// patches could add more. The dummy output spending the full reward is
	// excluded.
	RequiredOutputs [][]byte

	// LockTime is the transaction lock time (nLockTime).
	LockTime uint32
}

// Destroy releases the server-side block template.
func (t *BlockTemplate) Destroy() error {
	future, release := t.template.Destroy(t.ctx, func(p generated.BlockTemplate_destroy_Params) error {
		return setContextThread(p, t.thread)
	})
	defer release()
	_, err := future.Struct()
	return err
}

// GetBlockHeader returns the block header.
func (t *BlockTemplate) GetBlockHeader() ([]byte, error) {
	future, release := t.template.GetBlockHeader(t.ctx, func(p generated.BlockTemplate_getBlockHeader_Params) error {
		return setContextThread(p, t.thread)
	})
	defer release()
	result, err := future.Struct()
	if err != nil {
		return nil, err
	}
	header, err := result.Result()
	return bytes.Clone(header), err
}

// GetBlock returns the block.
//
// The block contains a dummy coinbase transaction that should not be used and
// may not match a transaction constructed from GetCoinbaseTx.
func (t *BlockTemplate) GetBlock() ([]byte, error) {
	future, release := t.template.GetBlock(t.ctx, func(p generated.BlockTemplate_getBlock_Params) error {
		return setContextThread(p, t.thread)
	})
	defer release()
	result, err := future.Struct()
	if err != nil {
		return nil, err
	}
	block, err := result.Result()
	return bytes.Clone(block), err
}

// GetTxFees returns fees per transaction, excluding the coinbase transaction.
func (t *BlockTemplate) GetTxFees() ([]int64, error) {
	future, release := t.template.GetTxFees(t.ctx, func(p generated.BlockTemplate_getTxFees_Params) error {
		return setContextThread(p, t.thread)
	})
	defer release()
	result, err := future.Struct()
	if err != nil {
		return nil, err
	}
	fees, err := result.Result()
	if err != nil {
		return nil, err
	}
	return copyInt64List(fees), nil
}

// GetCoinbaseTx returns the fields needed to construct a coinbase transaction.
func (t *BlockTemplate) GetCoinbaseTx() (CoinbaseTx, error) {
	future, release := t.template.GetCoinbaseTx(t.ctx, func(p generated.BlockTemplate_getCoinbaseTx_Params) error {
		return setContextThread(p, t.thread)
	})
	defer release()
	result, err := future.Struct()
	if err != nil {
		return CoinbaseTx{}, err
	}
	coinbase, err := result.Result()
	if err != nil {
		return CoinbaseTx{}, err
	}
	return copyCoinbaseTx(coinbase)
}

// GetCoinbaseMerklePath computes the merkle path to the coinbase transaction,
// ordered from the deepest.
func (t *BlockTemplate) GetCoinbaseMerklePath() ([][]byte, error) {
	future, release := t.template.GetCoinbaseMerklePath(t.ctx, func(p generated.BlockTemplate_getCoinbaseMerklePath_Params) error {
		return setContextThread(p, t.thread)
	})
	defer release()
	result, err := future.Struct()
	if err != nil {
		return nil, err
	}
	path, err := result.Result()
	if err != nil {
		return nil, err
	}
	return copyDataList(path)
}

// InterruptWait interrupts the current wait for the next block template.
func (t *BlockTemplate) InterruptWait() error {
	future, release := t.template.InterruptWait(t.ctx, nil)
	defer release()
	_, err := future.Struct()
	return err
}

// SubmitSolution constructs and broadcasts the block. It modifies the template
// in place, updating version, timestamp, nonce, and coinbase as well as the
// merkle root. Timestamp is a Unix timestamp, and coinbase must be the complete
// coinbase transaction, including witness data.
//
// It returns whether the block was accepted as a new block, a BIP22 failure
// reason, and a more detailed rejection reason.
//
// Unlike the submitblock RPC, SubmitSolution does not add a missing coinbase
// witness reserved value. Callers must provide a complete coinbase transaction,
// including the witness when a witness commitment is present.
//
// For heights <= 16, the BIP34 height push in CoinbaseTx.ScriptSigPrefix is
// only one byte long, so the coinbase scriptSig needs at least one additional
// byte of data to avoid bad-cb-length.
func (t *BlockTemplate) SubmitSolution(version, timestamp, nonce uint32, coinbase []byte) (bool, string, string, error) {
	future, release := t.template.SubmitSolution(t.ctx, func(p generated.BlockTemplate_submitSolution_Params) error {
		if err := setContextThread(p, t.thread); err != nil {
			return err
		}
		p.SetVersion(version)
		p.SetTimestamp(timestamp)
		p.SetNonce(nonce)
		return p.SetCoinbase(coinbase)
	})
	defer release()
	result, err := future.Struct()
	if err != nil {
		return false, "", "", err
	}
	var reason, debug string
	if result.HasReason() {
		reason, err = result.Reason()
		if err != nil {
			return false, "", "", err
		}
	}
	if result.HasDebug() {
		debug, err = result.Debug()
		if err != nil {
			return false, "", "", err
		}
	}
	return result.Result(), reason, debug, nil
}

// Release releases the local block template capability reference.
func (t *BlockTemplate) Release() {
	t.template.Release()
	t.thread.Release()
}

func copyInt64List(list capnp.Int64List) []int64 {
	out := make([]int64, list.Len())
	for i := range out {
		out[i] = list.At(i)
	}
	return out
}

func copyDataList(list capnp.DataList) ([][]byte, error) {
	out := make([][]byte, list.Len())
	for i := range out {
		data, err := list.At(i)
		if err != nil {
			return nil, err
		}
		out[i] = bytes.Clone(data)
	}
	return out, nil
}

func copyCoinbaseTx(tx generated.CoinbaseTx) (CoinbaseTx, error) {
	out := CoinbaseTx{
		Version:              tx.Version(),
		Sequence:             tx.Sequence(),
		BlockRewardRemaining: tx.BlockRewardRemaining(),
		LockTime:             tx.LockTime(),
	}
	var err error
	out.ScriptSigPrefix, err = tx.ScriptSigPrefix()
	if err != nil {
		return CoinbaseTx{}, err
	}
	out.ScriptSigPrefix = bytes.Clone(out.ScriptSigPrefix)
	out.Witness, err = tx.Witness()
	if err != nil {
		return CoinbaseTx{}, err
	}
	out.Witness = bytes.Clone(out.Witness)
	outputs, err := tx.RequiredOutputs()
	if err != nil {
		return CoinbaseTx{}, err
	}
	out.RequiredOutputs, err = copyDataList(outputs)
	if err != nil {
		return CoinbaseTx{}, err
	}
	return out, nil
}
