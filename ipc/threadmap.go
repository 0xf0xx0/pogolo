package ipc

import "context"

/// this pisses me off
/// kimi-generated

type threadMapServer struct{}

type threadServer struct {
	name string
}

func (threadMapServer) MakeThread(_ context.Context, call ThreadMap_makeThread) error {
	name, err := call.Args().Name()
	if err != nil {
		return err
	}
	results, err := call.AllocResults()
	if err != nil {
		return err
	}
	return results.SetResult(Thread_ServerToClient(&threadServer{name: name}))
}

func (t *threadServer) GetName(_ context.Context, call Thread_getName) error {
	results, err := call.AllocResults()
	if err != nil {
		return err
	}
	return results.SetResult(t.name)
}
