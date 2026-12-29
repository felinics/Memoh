package daemon

import (
	"sync"
)

// executionQueues runs the commands for each execution one at a time, in the
// order they arrive, while commands for different executions run
// concurrently. A command that waits for an execution's spawn to finish
// therefore does not hold up other executions.
type executionQueues struct {
	mu     sync.Mutex
	queues map[string][]func()
}

func newExecutionQueues() *executionQueues {
	return &executionQueues{queues: make(map[string][]func())}
}

// run queues f behind the earlier commands for executionID and counts it in
// wg until it returns.
func (q *executionQueues) run(executionID string, wg *sync.WaitGroup, f func()) {
	q.mu.Lock()
	pending, busy := q.queues[executionID]
	q.queues[executionID] = append(pending, f)
	q.mu.Unlock()
	if busy {
		return
	}
	wg.Go(func() { q.drain(executionID) })
}

func (q *executionQueues) drain(executionID string) {
	for {
		q.mu.Lock()
		pending := q.queues[executionID]
		if len(pending) == 0 {
			delete(q.queues, executionID)
			q.mu.Unlock()
			return
		}
		f := pending[0]
		q.queues[executionID] = pending[1:]
		q.mu.Unlock()
		f()
	}
}
