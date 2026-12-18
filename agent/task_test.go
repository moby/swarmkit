package agent

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/swarmkit/v2/agent/exec"
	"github.com/moby/swarmkit/v2/api"
	"github.com/moby/swarmkit/v2/log"
	"github.com/stretchr/testify/assert"
)

const debugLevel = 5

func init() {
	log.L.Logger.SetLevel(debugLevel)
}

func TestTaskManager(t *testing.T) {
	ctx := context.Background()
	task := &api.Task{
		Status:       api.TaskStatus{},
		DesiredState: api.TaskStateAccepted,
	}
	accepted := make(chan struct{})
	ready := make(chan struct{})
	shutdown := make(chan struct{})
	ctlr := &controllerStub{t: t, calls: map[string]int{}}

	tm := newTaskManager(ctx, task, ctlr, statusReporterFunc(func(ctx context.Context, taskID string, status *api.TaskStatus) error {
		switch status.State {
		case api.TaskStateAccepted:
			select {
			case <-accepted:
			default:
				close(accepted)
			}
		case api.TaskStatePreparing:
		case api.TaskStateReady:
			select {
			case <-ready:
			default:
				close(ready)
			}
		case api.TaskStateStarting:
		case api.TaskStateRunning:
			select {
			case <-ready:
			default:
				t.Fatal("should be running before ready")
			}
		case api.TaskStateCompleted:
			select {
			case <-shutdown:
			default:
				close(shutdown)
			}
		default:
			t.Fatalf("unexpected state encountered: %v", status.State)
		}

		return nil
	}))

	acceptedWait := accepted
	readyWait := ready
	shutdownWait := shutdown
	for {
		select {
		case <-acceptedWait:
			task.DesiredState = api.TaskStateReady // proceed to ready
			assert.NoError(t, tm.Update(ctx, task))
			acceptedWait = nil
		case <-readyWait:
			time.Sleep(time.Second)
			task.DesiredState = api.TaskStateRunning // proceed to running.
			assert.NoError(t, tm.Update(ctx, task))
			readyWait = nil
		case <-shutdownWait:
			assert.NoError(t, tm.Close())
			select {
			case <-tm.closed:
			default:
				t.Fatal("not actually closed")
			}

			assert.NoError(t, tm.Close()) // hit a second time to make sure it behaves
			assert.Equal(t, tm.Update(ctx, task), ErrClosed)

			assert.Equal(t, map[string]int{
				"start":   1,
				"wait":    1,
				"prepare": 1,
				"update":  2}, ctlr.calls)
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

type controllerStub struct {
	t *testing.T
	exec.Controller

	calls map[string]int
}

func (cs *controllerStub) Prepare(ctx context.Context) error {
	cs.calls["prepare"]++
	cs.t.Log("(*controllerStub).Prepare")
	return nil
}

func (cs *controllerStub) Start(ctx context.Context) error {
	cs.calls["start"]++
	cs.t.Log("(*controllerStub).Start")
	return nil
}

func (cs *controllerStub) Wait(ctx context.Context) error {
	cs.calls["wait"]++
	cs.t.Log("(*controllerStub).Wait")
	return nil
}

func (cs *controllerStub) Update(ctx context.Context, task *api.Task) error {
	cs.calls["update"]++
	cs.t.Log("(*controllerStub).Update")
	return nil
}

func (cs *controllerStub) Remove(ctx context.Context) error {
	cs.calls["remove"]++
	cs.t.Log("(*controllerStub).Remove")
	return nil
}

func (cs *controllerStub) Close() error {
	cs.calls["close"]++
	cs.t.Log("(*controllerStub).Close")
	return nil
}

// blockingController blocks in Wait and Shutdown until the operation is
// cancelled or, for Shutdown, a delay has passed. It records how many
// operations run at once.
type blockingController struct {
	exec.Controller

	mu        sync.Mutex
	active    int // operations currently running
	maxActive int // largest value of active seen
	waits     int
	shutdowns int
}

func (c *blockingController) enter(counter *int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*counter++
	c.active++
	c.maxActive = max(c.maxActive, c.active)
}

func (c *blockingController) exit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active--
}

func (c *blockingController) Update(ctx context.Context, task *api.Task) error {
	return nil
}

func (c *blockingController) Wait(ctx context.Context) error {
	c.enter(&c.waits)
	defer c.exit()
	<-ctx.Done()
	return ctx.Err()
}

func (c *blockingController) Shutdown(ctx context.Context) error {
	c.enter(&c.shutdowns)
	defer c.exit()
	select {
	case <-time.After(2 * time.Second):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *blockingController) Close() error {
	return nil
}

func (c *blockingController) counts() (active, maxActive, waits, shutdowns int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active, c.maxActive, c.waits, c.shutdowns
}

func newRunningTaskManager(t *testing.T, ctlr exec.Controller) (*taskManager, *api.Task) {
	task := &api.Task{
		ID:           "task1",
		DesiredState: api.TaskStateRunning,
		Status:       api.TaskStatus{State: api.TaskStateRunning},
	}
	tm := newTaskManager(t.Context(), task, ctlr, statusReporterFunc(func(context.Context, string, *api.TaskStatus) error {
		return nil
	}))
	t.Cleanup(func() { assert.NoError(t, tm.Close()) })
	return tm, task
}

// TestTaskManagerRetryWithOperationInFlight checks that the delayed retry
// after an operation returned ErrTaskRetry does not start an operation when
// a task update has already started one.
func TestTaskManagerRetryWithOperationInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		ctlr := &blockingController{}
		tm, task := newRunningTaskManager(t, ctlr)
		synctest.Wait() // first Wait is running

		update := func(label string) {
			t.Helper()
			task = task.Copy()
			task.Annotations.Labels = map[string]string{"update": label}
			assert.NoError(t, tm.Update(ctx, task))
			synctest.Wait()
		}

		// Cancels the first Wait, which returns ErrTaskRetry and starts the
		// retry backoff.
		update("1")
		// No operation is in flight, so this starts the second Wait.
		update("2")
		// Let the retry backoff expire.
		time.Sleep(2 * time.Second)
		synctest.Wait()

		active, maxActive, waits, _ := ctlr.counts()
		assert.Equal(t, 1, maxActive, "operations running at once")
		assert.Equal(t, 1, active)
		assert.Equal(t, 2, waits)

		// The running operation must still be cancelled by updates.
		update("3")
		active, _, _, _ = ctlr.counts()
		assert.Equal(t, 0, active, "operations left running after an update")
	})
}

// TestTaskManagerShutdownThenRemove checks that the controller is shut down
// once when the desired state moves to SHUTDOWN and then to REMOVE within
// the retry backoff, as when a service is updated and then removed.
func TestTaskManagerShutdownThenRemove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		ctlr := &blockingController{}
		tm, task := newRunningTaskManager(t, ctlr)
		synctest.Wait()

		task = task.Copy()
		task.DesiredState = api.TaskStateShutdown
		assert.NoError(t, tm.Update(ctx, task))
		synctest.Wait()
		time.Sleep(200 * time.Millisecond)

		task = task.Copy()
		task.DesiredState = api.TaskStateRemove
		assert.NoError(t, tm.Update(ctx, task))
		time.Sleep(5 * time.Second)
		synctest.Wait()

		active, maxActive, _, shutdowns := ctlr.counts()
		assert.Equal(t, 1, maxActive, "operations running at once")
		assert.Equal(t, 0, active)
		assert.Equal(t, 1, shutdowns)
	})
}

// TestTaskManagerCloseDuringRetryBackoff checks that closing the task
// manager during the retry backoff leaves no goroutine behind. synctest.Test
// fails if a goroutine started in the bubble is still blocked at the end.
func TestTaskManagerCloseDuringRetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		ctlr := &blockingController{}
		tm, task := newRunningTaskManager(t, ctlr)
		synctest.Wait()

		// Cancel the running Wait so that it returns ErrTaskRetry.
		task = task.Copy()
		task.Annotations.Labels = map[string]string{"update": "1"}
		assert.NoError(t, tm.Update(ctx, task))
		synctest.Wait()

		assert.NoError(t, tm.Close())
		time.Sleep(2 * time.Second)
	})
}
