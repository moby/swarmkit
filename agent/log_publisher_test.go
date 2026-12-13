package agent

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/moby/swarmkit/v2/api"
	"github.com/moby/swarmkit/v2/connectionbroker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type countingLogBroker struct {
	api.UnimplementedLogBrokerServer
	counts chan map[string]int
}

func (b *countingLogBroker) PublishLogs(stream api.LogBroker_PublishLogsServer) error {
	counts := make(map[string]int)
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if msg.Close {
			b.counts <- counts
			return stream.SendAndClose(&api.PublishLogsResponse{})
		}
		for _, entry := range msg.Messages {
			counts[entry.Context.TaskID]++
		}
	}
}

func newLogTestAgent(t *testing.T) (*Agent, <-chan map[string]int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	broker := &countingLogBroker{counts: make(chan map[string]int, 1)}
	api.RegisterLogBrokerServer(server, broker)
	go server.Serve(listener)

	cc, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { cc.Close() })
	a := &Agent{sessionq: make(chan sessionOperation)}
	go func() {
		op := <-a.sessionq
		op.response <- op.fn(&session{conn: &connectionbroker.Conn{ClientConn: cc}})
	}()

	return a, broker.counts
}

func TestConcurrentLogPublishing(t *testing.T) {
	a, counts := newLogTestAgent(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	publisher, closeStream, err := a.Publisher(ctx, "subscription")
	require.NoError(t, err)

	// Like worker.Subscribe, publish logs from both tasks on one subscription.
	const lines = 500
	var wg sync.WaitGroup
	for _, id := range []string{"one", "two"} {
		wg.Go(func() {
			msg := api.LogMessage{Context: api.LogContext{TaskID: id}, Data: make([]byte, 1024)}
			for range lines {
				if !assert.NoError(t, publisher.Publish(ctx, msg)) {
					return
				}
			}
		})
	}
	wg.Wait()
	closeStream()
	select {
	case got := <-counts:
		require.Equal(t, map[string]int{"one": lines, "two": lines}, got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
