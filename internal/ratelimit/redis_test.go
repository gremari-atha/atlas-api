package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type failingRedis struct{ redis.Cmdable }

func (f failingRedis) TxPipeline() redis.Pipeliner { return failingPipeline{} }

func (f failingRedis) EvalSha(context.Context, string, []string, ...interface{}) *redis.Cmd {
	return redis.NewCmdResult(nil, errors.New("down"))
}

func (f failingRedis) Eval(context.Context, string, []string, ...interface{}) *redis.Cmd {
	return redis.NewCmdResult(nil, errors.New("down"))
}

type failingPipeline struct{ redis.Pipeliner }

func (f failingPipeline) Incr(context.Context, string) *redis.IntCmd {
	return redis.NewIntCmd(context.Background())
}
func (f failingPipeline) TTL(context.Context, string) *redis.DurationCmd {
	return redis.NewDurationCmd(context.Background(), time.Second)
}
func (f failingPipeline) Exec(context.Context) ([]redis.Cmder, error) { return nil, errors.New("down") }

func TestFailOpen(t *testing.T) {
	l := NewRedis(failingRedis{})
	ok, _ := l.Allow(context.Background(), Policy{Limit: 1, Window: time.Minute, FailOpen: true}, "tenant")
	if !ok {
		t.Fatal("transient failure did not fail open")
	}
}
