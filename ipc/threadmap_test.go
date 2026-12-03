package ipc

import (
	"context"
	"testing"

	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/ipc/generated"
)

func TestThreadMapMakePool(t *testing.T) {
	ctx := context.Background()
	threadMap := generated.ThreadMap_ServerToClient(threadMapServer{})
	defer threadMap.Release()

	future, release := threadMap.MakePool(ctx, func(p generated.ThreadMap_makePool_Params) error {
		p.SetCount(2)
		return nil
	})
	defer release()
	if _, err := future.Struct(); err != nil {
		t.Fatal(err)
	}
}

func TestThreadMapMakeThread(t *testing.T) {
	for _, name := range []string{"pogolo-main", "pogolo-wait-tip"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			threadMap := generated.ThreadMap_ServerToClient(threadMapServer{})
			defer threadMap.Release()

			future, release := threadMap.MakeThread(ctx, func(p generated.ThreadMap_makeThread_Params) error {
				return p.SetName(name)
			})
			defer release()
			result, err := future.Struct()
			if err != nil {
				t.Fatal(err)
			}
			thread := result.Result().AddRef()
			defer thread.Release()

			nameFuture, nameRelease := thread.GetName(ctx, nil)
			defer nameRelease()
			nameResult, err := nameFuture.Struct()
			if err != nil {
				t.Fatal(err)
			}
			got, err := nameResult.Result()
			if err != nil {
				t.Fatal(err)
			}
			if got != name {
				t.Fatalf("thread name = %q, want %q", got, name)
			}
		})
	}
}
