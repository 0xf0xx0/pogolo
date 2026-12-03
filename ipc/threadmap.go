package ipc

import (
	"context"

	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/ipc/generated"
)

/// this pisses me off
/// kimi-generated

type threadMapServer struct{}

type threadServer struct {
	name string
}

func (threadMapServer) MakeThread(_ context.Context, call generated.ThreadMap_makeThread) error {
	name, err := call.Args().Name()
	if err != nil {
		return err
	}
	results, err := call.AllocResults()
	if err != nil {
		return err
	}
	return results.SetResult(generated.Thread_ServerToClient(&threadServer{name: name}))
}

func (threadMapServer) MakePool(_ context.Context, call generated.ThreadMap_makePool) error {
	// Go RPC dispatch does not require a preallocated native thread pool.
	_, err := call.AllocResults()
	return err
}

func (t *threadServer) GetName(_ context.Context, call generated.Thread_getName) error {
	results, err := call.AllocResults()
	if err != nil {
		return err
	}
	return results.SetResult(t.name)
}
