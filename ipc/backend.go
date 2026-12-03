package ipc

import (
	"context"
	"errors"
	"net"

	"capnproto.org/go/capnp/v3/flowcontrol"
	"capnproto.org/go/capnp/v3/rpc"
	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/ipc/generated"
	"github.com/btcsuite/btcd/chainhash/v2"
)

/// TODO: streamline async chatter
/// TODO: abstraction

type IpcClient struct {
	rpc           *generated.Rpc
	mining        *generated.Mining
	ctx           context.Context
	mainThread    generated.Thread
	waitTipThread generated.Thread
	releaseFunc   func()
}

type ipcContextParams interface {
	NewContext() (generated.Context, error)
}

func setContextThread(params ipcContextParams, thread generated.Thread) error {
	ipcContext, err := params.NewContext()
	if err != nil {
		return err
	}
	return ipcContext.SetThread(thread.AddRef())
}

type blockRef struct {
	Height uint64
	Hash   chainhash.Hash
}

// GetBlockTemplate constructs a new block template.
//
// Template creation waits for the tip to be connected and IBD to complete. If
// the best header is ahead of the tip, it also waits for the tip to catch up.
// Bitcoin Core recommends disabling this cooldown on regtest and signets with
// only one miner because it could stall.
func (c *IpcClient) GetBlockTemplate() (*BlockTemplate, error) {
	future, release := c.mining.CreateNewBlock(c.ctx, func(m generated.Mining_createNewBlock_Params) error {
		if err := setContextThread(m, c.mainThread); err != nil {
			return err
		}
		/// TODO: toggle on regtest?
		// m.SetCooldown(false)
		return m.SetOptions(generated.BlockCreateOptions{ /* use default opts, we don't need anything special */ })
	})
	defer release()
	res, err := future.Struct()
	if err != nil {
		return nil, err
	}
	return &BlockTemplate{
		template: res.Result().AddRef(),
		ctx:      c.ctx,
		thread:   c.mainThread,
	}, nil
}

// SubmitBlock processes a fully assembled block.
//
// Similar to the submitblock RPC, it accepts a complete block, validates it,
// and, if accepted as new, processes it into chainstate. Accepted blocks may
// then be announced to peers through normal validation signals. It returns
// whether the block was accepted and, on failure, a BIP22 failure reason.
//
// Unlike the submitblock RPC, SubmitBlock does not add a missing coinbase
// witness reserved value. The block must be fully formed, including the
// coinbase witness when a witness commitment is present.
func (c *IpcClient) SubmitBlock(block []byte) (bool, string, error) {
	future, release := c.mining.SubmitBlock(c.ctx, func(m generated.Mining_submitBlock_Params) error {
		if err := setContextThread(m, c.mainThread); err != nil {
			return err
		}
		return m.SetBlock(block)
	})
	defer release()
	res, err := future.Struct()
	if err != nil {
		return false, "", err
	}
	reason := ""
	if res.HasReason() {
		reason, err = res.Reason()
		if err != nil {
			return false, "", err
		}
	}
	return res.Result(), reason, nil
}

// GetTip returns the hash and height of the current chain tip.
func (c *IpcClient) GetTip() (blockRef, error) {
	out := blockRef{}
	future, release := c.mining.GetTip(c.ctx, func(m generated.Mining_getTip_Params) error {
		return setContextThread(m, c.mainThread)
	})
	defer release()
	res, err := future.Struct()
	if err != nil {
		return out, err
	}
	ref, err := res.Result()
	if err != nil {
		return out, err
	}
	if err := c.decodeBlockRef(&out, ref); err != nil {
		return out, err
	}
	return out, nil
}

func (*IpcClient) decodeBlockRef(out *blockRef, ref generated.BlockRef) error {
	out.Height = uint64(ref.Height())
	if ref.HasHash() {
		hashy, err := ref.Hash()
		if err != nil {
			return err
		}
		out.Hash = chainhash.Hash(hashy)
	}
	return nil
}

// IsIBD reports whether Initial Block Download is still in progress.
func (c *IpcClient) IsIBD() (bool, error) {
	future, release := c.mining.IsInitialBlockDownload(c.ctx, func(m generated.Mining_isInitialBlockDownload_Params) error {
		return setContextThread(m, c.mainThread)
	})
	defer release()
	res, err := future.Struct()
	if err != nil {
		return false, err
	}
	return res.Result(), nil
}

// WaitTipChanged waits for the connected tip to differ from currentTip.
// During node initialization, it waits until the tip is connected regardless
// of timeout. The timeout is expressed in milliseconds.
//
// It returns the hash and height of the current chain tip after the call.
func (c *IpcClient) WaitTipChanged(currentTip *chainhash.Hash, timeoutMs float64) (blockRef, error) {
	out := blockRef{}

	future, release := c.mining.WaitTipChanged(c.ctx, func(m generated.Mining_waitTipChanged_Params) error {
		if err := setContextThread(m, c.waitTipThread); err != nil {
			return err
		}
		/// optional tip
		if currentTip != nil {
			if err := m.SetCurrentTip(currentTip[:]); err != nil {
				return err
			}
		}
		m.SetTimeout(timeoutMs)
		return nil
	})
	defer release()
	r, err := future.Struct()
	if err != nil {
		return out, err
	}
	ref, err := r.Result()
	if err != nil {
		return out, err
	}
	if err := c.decodeBlockRef(&out, ref); err != nil {
		return out, err
	}
	return out, nil
}

func (c *IpcClient) Release() {
	c.releaseFunc()
}

func NewClient(conn net.Conn, ctx context.Context) (*IpcClient, error) {
	stream := rpc.NewStreamTransport(conn)
	rpcConn := rpc.NewConn(stream, &rpc.Options{
		BaseContext: func() context.Context {
			return ctx
		},
	})
	initClient := generated.Init(rpcConn.Bootstrap(ctx))
	localMap := generated.ThreadMap_ServerToClient(threadMapServer{})

	releases := []func(){
		func() { _ = rpcConn.Close() },
		initClient.Release,
		localMap.Release,
	}
	cleanup := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	initialized := false
	defer func() {
		if !initialized {
			cleanup()
		}
	}()

	constructFuture, constructRelease := initClient.Construct(ctx, func(i generated.Init_construct_Params) error {
		return i.SetThreadMap(localMap.AddRef())
	})
	releases = append(releases, constructRelease)
	constructResult, err := constructFuture.Struct()
	if err != nil {
		return nil, err
	}
	if !constructResult.HasThreadMap() {
		return nil, errors.New("IPC construct returned no thread map")
	}
	remoteMap := constructResult.ThreadMap().AddRef()
	releases = append(releases, remoteMap.Release)

	mainFuture, mainRelease := remoteMap.MakeThread(ctx, func(p generated.ThreadMap_makeThread_Params) error {
		return p.SetName("pogolo-main")
	})
	releases = append(releases, mainRelease)
	mainResult, err := mainFuture.Struct()
	if err != nil {
		return nil, err
	}
	if !mainResult.HasResult() {
		return nil, errors.New("IPC main thread returned no result")
	}
	mainThread := mainResult.Result().AddRef()
	releases = append(releases, mainThread.Release)

	waitTipFuture, waitTipRelease := remoteMap.MakeThread(ctx, func(p generated.ThreadMap_makeThread_Params) error {
		return p.SetName("pogolo-wait-tip")
	})
	releases = append(releases, waitTipRelease)
	waitTipResult, err := waitTipFuture.Struct()
	if err != nil {
		return nil, err
	}
	if !waitTipResult.HasResult() {
		return nil, errors.New("IPC wait-tip thread returned no result")
	}
	waitTipThread := waitTipResult.Result().AddRef()
	releases = append(releases, waitTipThread.Release)

	miningFuture, miningRelease := initClient.MakeMining(ctx, func(i generated.Init_makeMining_Params) error {
		return setContextThread(i, mainThread)
	})
	releases = append(releases, miningRelease)
	mresult, err := miningFuture.Struct()
	if err != nil {
		return nil, err
	}
	if !mresult.HasResult() {
		return nil, errors.New("IPC make mining returned no result")
	}
	miningResult := mresult.Result().AddRef()
	releases = append(releases, miningResult.Release)
	miningResult.SetFlowLimiter(flowcontrol.NewFixedLimiter(1 << 16))

	client := &IpcClient{
		mining:        &miningResult,
		ctx:           ctx,
		mainThread:    mainThread,
		waitTipThread: waitTipThread,
		releaseFunc:   cleanup,
	}
	initialized = true
	return client, nil
}
