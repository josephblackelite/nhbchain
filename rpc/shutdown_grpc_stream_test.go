package rpc

import (
	"context"
	"testing"
	"time"

	posv1 "nhbchain/proto/pos"
)

// TestShutdownEndsAnOpenGRPCFinalityStream states that stopping the RPC server
// while a client holds a gRPC finality stream open ends that stream and returns,
// and does not panic. The finality stream is served through net/http
// (grpc.Server.ServeHTTP), and grpc's GracefulStop calls Drain on every
// registered transport, which that transport does not implement: it panics
// "Drain() is not implemented" in the goroutine Shutdown starts, which takes the
// whole process down. Before the fix this test killed the test binary.
func TestShutdownEndsAnOpenGRPCFinalityStream(t *testing.T) {
	srv, addr := newServedStreamServer(t, ServerConfig{})
	client := newFinalityClient(t, addr)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.SubscribeFinality(ctx, &posv1.SubscribeFinalityRequest{})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		ended <- err
	}()

	// The stream is admitted and served by grpc once the server holds a slot for
	// it and has had time to register the transport.
	waitOpenStreams(t, srv, 1)
	select {
	case err := <-ended:
		t.Fatalf("the stream ended before shutdown: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	returned := make(chan error, 1)
	go func() { returned <- srv.Shutdown(shutdownCtx) }()

	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatalf("Shutdown did not return with a finality stream open")
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatalf("the stream ended without an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the open finality stream was not ended by Shutdown")
	}
}
