package providersync

import (
	"context"
	"sync"

	"github.com/permaily-org/permaily/internal/providers"
)

// Class is one kind of reservation of the pool (ADR 0042, "Memory").
type Class int

const (
	// ClassRaw: one raw import, its body and everything Store allocates.
	ClassRaw Class = iota
	// ClassPages: a poll's two pages, taken when the poll starts.
	ClassPages
	// ClassIMAPSession: an IMAP session's non-literal answers and its TLS.
	ClassIMAPSession
	// ClassConnection: a provider HTTPS connection, taken before its dial
	// (the egress's, composed by pull request 9).
	ClassConnection
	// ClassConnect: connecting and the operator's routes, outside the
	// poller's slots; a fifth is refused at once.
	ClassConnect
)

// classOf is each class's reservation and how many may be held at once.
var classOf = map[Class]struct {
	bytes int64
	most  int
}{
	ClassRaw:         {RawImportBytes, RawImports},
	ClassPages:       {PageBytes, PageReservations},
	ClassIMAPSession: {IMAPSessionBytes, IMAPSessions},
	ClassConnection:  {ConnectionBytes, Connections},
	ClassConnect:     {ConnectBytes, ConnectRequests},
}

// PoolBytes is what every class holds at once at its limit: the classes'
// sum, which must stay inside ProviderBytes (289 MiB of 320 MiB).
func PoolBytes() int64 {
	var n int64
	for _, c := range classOf {
		n += c.bytes * int64(c.most)
	}
	return n
}

// Pool is providersync's memory pool, ProviderBytes beside SMTP's budget
// (ADR 0042, "Memory"): a reservation is taken before anything of its
// class is read, sized to the class's worst case, and released when its
// stage ends. One that waits past ReserveWait is ErrBusy before it
// allocates; a fifth connect request is refused at once.
type Pool struct {
	clock Clock

	mu    sync.Mutex
	held  map[Class]int
	bytes int64
	wake  chan struct{}
	// rawMade is how many bodies' buffers this pool made (rawFree).
	rawMade int
}

// NewPool is an empty pool on clock.
func NewPool(clock Clock) *Pool {
	return &Pool{clock: clock, held: map[Class]int{}, wake: make(chan struct{})}
}

// Held is how many reservations of c are held, and the bytes of every
// class together.
func (p *Pool) Held(c Class) (int, int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[c], p.bytes
}

func (p *Pool) tryTake(c Class) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := classOf[c]
	if p.held[c] >= k.most || p.bytes+k.bytes > ProviderBytes {
		return false
	}
	p.held[c]++
	p.bytes += k.bytes
	return true
}

// Reserve takes one reservation of c, waiting at most ReserveWait on the
// clock for one to be released: providers.ErrBusy after it, ctx's error
// when it ends first. release gives it back, once, however the stage ends.
func (p *Pool) Reserve(ctx context.Context, c Class) (release func(), err error) {
	if _, ok := classOf[c]; !ok {
		return nil, providers.ErrInvalid
	}
	if p.tryTake(c) {
		return p.releaser(c), nil
	}
	if c == ClassConnect {
		return nil, providers.ErrBusy
	}
	timeout := make(chan struct{})
	stop := p.clock.AfterFunc(ReserveWait, func() { close(timeout) })
	defer stop()
	for {
		p.mu.Lock()
		wake := p.wake
		p.mu.Unlock()
		if p.tryTake(c) {
			return p.releaser(c), nil
		}
		select {
		case <-wake:
		case <-timeout:
			if p.tryTake(c) {
				return p.releaser(c), nil
			}
			return nil, providers.ErrBusy
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Pool) releaser(c Class) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.held[c]--
			p.bytes -= classOf[c].bytes
			close(p.wake)
			p.wake = make(chan struct{})
			p.mu.Unlock()
		})
	}
}

// rawBuffer is a body's buffer, MaxMessageBytes and one byte more, taken
// under a raw reservation: a free one, or one made when none is free, a
// buffer that never grows (Source.Raw writes into it without growing it).
// Every buffer made is kept for the next import (rawFree), so at most
// RawImports are held, never more than the reservations (F16; a sync.Pool
// could keep more, per processor and across collections).
func (p *Pool) rawBuffer() *[]byte {
	select {
	case b := <-rawFree:
		return b
	default:
	}
	p.mu.Lock()
	p.rawMade++
	p.mu.Unlock()
	b := make([]byte, providers.MaxMessageBytes+1)
	return &b
}

// putRaw gives a body's buffer back; one past RawImports is dropped.
func (p *Pool) putRaw(b *[]byte) {
	select {
	case rawFree <- b:
	default:
	}
}

// rawFree are the bodies' buffers free for the next import, the process's:
// an enclave runs one engine, whose pool's RawImports reservations bound
// how many are in use, so at most RawImports are ever made (more engines
// in one process, as tests run, share them).
var rawFree = make(chan *[]byte, RawImports)

// RawMade is how many bodies' buffers the pool made.
func (p *Pool) RawMade() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rawMade
}
