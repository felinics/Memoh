package daemon

import (
	"sync"
)

// terminalQueues runs the commands for each terminal one at a time, in the
// order they arrive, while commands for different terminals run
// concurrently. A command that waits for a terminal's spawn to finish
// therefore does not hold up other terminals.
type terminalQueues struct {
	mu     sync.Mutex
	queues map[string][]func()
}

func newTerminalQueues() *terminalQueues {
	return &terminalQueues{queues: make(map[string][]func())}
}

// run queues f behind the earlier commands for terminalID and counts it in
// wg until it returns.
func (q *terminalQueues) run(terminalID string, wg *sync.WaitGroup, f func()) {
	q.mu.Lock()
	pending, busy := q.queues[terminalID]
	q.queues[terminalID] = append(pending, f)
	q.mu.Unlock()
	if busy {
		return
	}
	wg.Go(func() { q.drain(terminalID) })
}

func (q *terminalQueues) drain(terminalID string) {
	for {
		q.mu.Lock()
		pending := q.queues[terminalID]
		if len(pending) == 0 {
			delete(q.queues, terminalID)
			q.mu.Unlock()
			return
		}
		f := pending[0]
		q.queues[terminalID] = pending[1:]
		q.mu.Unlock()
		f()
	}
}
