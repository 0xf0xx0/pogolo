package ipc

import (
	"context"
	"errors"
	"net"

	"capnproto.org/go/capnp/v3/flowcontrol"
	"capnproto.org/go/capnp/v3/rpc"
	"github.com/btcsuite/btcd/chainhash/v2"
)

/// TODO: streamline async chatter
/// TODO: abstraction

type ipcClient struct {
	rpc           *Rpc
	mining        *Mining
	ctx           context.Context
	mainThread    Thread
	waitTipThread Thread
	releaseFunc   func()
}

type ipcContextParams interface {
	NewContext() (Context, error)
}

func setContextThread(params ipcContextParams, thread Thread) error {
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

// TODO: do we need to return a *BlockTemplate?
func (c *ipcClient) GetBlockTemplate() (BlockTemplate, error) {
	future, release := c.mining.CreateNewBlock(c.ctx, func(m Mining_createNewBlock_Params) error {
		if err := setContextThread(m, c.mainThread); err != nil {
			return err
		}
		return m.SetOptions(BlockCreateOptions{ /* use default opts, we don't need anything special */ })
	})
	defer release()
	res, err := future.Struct()
	if err != nil {
		return BlockTemplate{}, err
	}
	tmpl := res.Result()
	return tmpl.AddRef(), nil
}
func (c *ipcClient) SubmitBlock(block []byte) (bool, string, error) {
	future, release := c.mining.SubmitBlock(c.ctx, func(m Mining_submitBlock_Params) error {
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
func (c *ipcClient) GetTip() (blockRef, error) {
	out := blockRef{}
	future, release := c.mining.GetTip(c.ctx, func(m Mining_getTip_Params) error {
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

func (*ipcClient) decodeBlockRef(out *blockRef, ref BlockRef) error {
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
func (c *ipcClient) IsIBD() (bool, error) {
	future, release := c.mining.IsInitialBlockDownload(c.ctx, func(m Mining_isInitialBlockDownload_Params) error {
		return setContextThread(m, c.mainThread)
	})
	defer release()
	res, err := future.Struct()
	if err != nil {
		return false, err
	}
	return res.Result(), nil
}

func (c *ipcClient) WaitTipChanged(currentTip *chainhash.Hash, timeout float64) (blockRef, error) {
	out := blockRef{}

	future, release := c.mining.WaitTipChanged(c.ctx, func(m Mining_waitTipChanged_Params) error {
		if err := setContextThread(m, c.waitTipThread); err != nil {
			return err
		}
		/// optional tip
		if currentTip != nil {
			if err := m.SetCurrentTip(currentTip[:]); err != nil {
				return err
			}
		}
		m.SetTimeout(timeout)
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

func (c *ipcClient) Release() {
	c.releaseFunc()
}

func NewClient(conn net.Conn, ctx context.Context) (*ipcClient, error) {
	stream := rpc.NewStreamTransport(conn)
	rpcConn := rpc.NewConn(stream, &rpc.Options{
		BaseContext: func() context.Context {
			return ctx
		},
	})
	initClient := Init(rpcConn.Bootstrap(ctx))
	localMap := ThreadMap_ServerToClient(threadMapServer{})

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

	constructFuture, constructRelease := initClient.Construct(ctx, func(i Init_construct_Params) error {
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

	mainFuture, mainRelease := remoteMap.MakeThread(ctx, func(p ThreadMap_makeThread_Params) error {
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

	waitTipFuture, waitTipRelease := remoteMap.MakeThread(ctx, func(p ThreadMap_makeThread_Params) error {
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

	miningFuture, miningRelease := initClient.MakeMining(ctx, func(i Init_makeMining_Params) error {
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

	client := &ipcClient{
		mining:        &miningResult,
		ctx:           ctx,
		mainThread:    mainThread,
		waitTipThread: waitTipThread,
		releaseFunc:   cleanup,
	}
	initialized = true
	return client, nil
}
