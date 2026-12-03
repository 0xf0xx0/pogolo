package ipc

import (
	"context"
	"net"
	"os"
	"testing"
	"time"
)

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
	if _, err := template.GetTxFees(); err != nil {
		t.Fatalf("GetTxFees: %v", err)
	}
	if _, err := template.GetTxSigops(); err != nil {
		t.Fatalf("GetTxSigops: %v", err)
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
