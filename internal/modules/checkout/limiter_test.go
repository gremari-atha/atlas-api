package checkout_test

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestCheckoutLimiterStalledRedisHasBoundedFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(io.Discard, conn)
	}()
	client := redis.NewClient(&redis.Options{Addr: listener.Addr().String()})
	defer client.Close()
	start := time.Now()
	err = checkout.NewLimiter(client, 5, 20).Allow(context.Background(), uuid.New(), uuid.New(), "192.0.2.1", uuid.New())
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("stalled Redis didn't fail bounded: %s %v", time.Since(start), err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out Redis connection retained")
	}
}
