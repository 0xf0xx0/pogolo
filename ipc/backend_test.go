package ipc

import (
	"bytes"
	"context"
	"net"
	"os"
	"testing"
	"time"

	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/ipc/generated"
)

type checkBlockServer struct {
	generated.Mining_Server
	checkPow        bool
	checkMerkleRoot bool
	block           []byte
}

func (s *checkBlockServer) CheckBlock(_ context.Context, call generated.Mining_checkBlock) error {
	options, err := call.Args().Options()
	if err != nil {
		return err
	}
	s.checkPow = options.CheckPow()
	s.checkMerkleRoot = options.CheckMerkleRoot()
	s.block, err = call.Args().Block()
	if err != nil {
		return err
	}
	s.block = bytes.Clone(s.block)
	results, err := call.AllocResults()
	if err != nil {
		return err
	}
	results.SetResult(true)
	return nil
}

func TestCheckBlockOptions(t *testing.T) {
	server := &checkBlockServer{}
	mining := generated.Mining_ServerToClient(server)
	defer mining.Release()
	thread := generated.Thread_ServerToClient(&threadServer{name: "test"})
	defer thread.Release()
	client := IpcClient{
		mining:     &mining,
		ctx:        context.Background(),
		mainThread: thread,
	}

	block := []byte{1, 2, 3}
	valid, _, err := client.CheckBlock(block)
	if err != nil {
		t.Fatal(err)
	}
	if !valid {
		t.Fatal("CheckBlock returned false")
	}
	if server.checkPow {
		t.Fatal("proof-of-work check enabled, want disabled")
	}
	if server.checkMerkleRoot {
		t.Fatal("merkle-root check enabled, want disabled")
	}
	if !bytes.Equal(server.block, block) {
		t.Fatalf("block = %v, want %v", server.block, block)
	}
}

func TestLiveBlockTemplate(t *testing.T) {
	socketPath := os.Getenv("POGOLO_IPC_TEST_SOCKET")
	if socketPath == "" {
		t.Skip("set POGOLO_IPC_TEST_SOCKET to run the live IPC test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(conn, ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Release()

	tip, err := client.GetTip()
	if err != nil {
		t.Fatalf("GetTip: %v", err)
	}
	t.Logf("tip: height=%d hash=%s", tip.Height, tip.Hash)

	template, err := client.GetBlockTemplate()
	if err != nil {
		t.Fatal(err)
	}
	defer template.Release()

	header, err := template.GetBlockHeader()
	if err != nil {
		t.Fatalf("GetBlockHeader: %v", err)
	}
	if len(header) != 80 {
		t.Fatalf("block header length = %d, want 80", len(header))
	}
	block, err := template.GetBlock()
	if err != nil {
		t.Fatalf("GetBlock: %v", err)
	}
	if len(block) < 80 {
		t.Fatalf("block length = %d, want at least 80", len(block))
	}
	valid, reason, err := client.CheckBlock(block)
	if err != nil {
		t.Fatalf("CheckBlock: %v", err)
	}
	if !valid {
		t.Fatalf("CheckBlock rejected template without proof-of-work check: %s", reason)
	}
	if _, err := template.GetTxFees(); err != nil {
		t.Fatalf("GetTxFees: %v", err)
	}
	coinbase, err := template.GetCoinbaseTx()
	if err != nil {
		t.Fatalf("GetCoinbaseTx: %v", err)
	}
	if len(coinbase.RequiredOutputs) == 0 {
		t.Fatal("coinbase has no required outputs")
	}
	if _, err := template.GetCoinbaseMerklePath(); err != nil {
		t.Fatalf("GetCoinbaseMerklePath: %v", err)
	}
	if err := template.Destroy(); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
}
