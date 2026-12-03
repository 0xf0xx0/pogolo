package ipc

import (
	"context"
	"testing"
)

func TestThreadMapMakeThread(t *testing.T) {
	for _, name := range []string{"pogolo-main", "pogolo-wait-tip"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			threadMap := ThreadMap_ServerToClient(threadMapServer{})
			defer threadMap.Release()

			future, release := threadMap.MakeThread(ctx, func(p ThreadMap_makeThread_Params) error {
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
