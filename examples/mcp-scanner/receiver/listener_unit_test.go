package main

import (
	"errors"
	"net"
	"testing"
)

// Each Accept sequence offers one inert connection, then a terminal error.
type singleOffer struct {
	net.Listener
	next net.Conn
}

func (l *singleOffer) Accept() (net.Conn, error) {
	c := l.next
	l.next = nil
	if c == nil {
		return nil, net.ErrClosed
	}
	return c, nil
}

type trackedConnection struct {
	net.Conn
	closed bool
	err    error
}

func (c *trackedConnection) Close() error {
	c.closed = true
	return c.err
}

func TestBoundedListenerReleasesOneSlotEvenOnCloseError(t *testing.T) {
	source := &singleOffer{}
	listener := &boundedListener{Listener: source, slots: make(chan struct{}, 1)}
	accept := func(c *trackedConnection) net.Conn {
		t.Helper()
		source.next = c
		conn, err := listener.Accept()
		if err != nil || conn == nil || c.closed {
			t.Fatal("available slot did not admit connection", err)
		}
		return conn
	}
	requireFull := func() {
		t.Helper()
		extra := &trackedConnection{}
		source.next = extra
		conn, err := listener.Accept()
		if conn != nil || !errors.Is(err, net.ErrClosed) || !extra.closed {
			t.Fatal("excess connection must close before returning the listener error", err)
		}
	}
	first := &trackedConnection{err: errors.New("close failed")}
	a := accept(first)
	requireFull()
	if err := a.Close(); !errors.Is(err, first.err) || !first.closed {
		t.Fatal("underlying close failure lost", err)
	}
	b := accept(&trackedConnection{})
	_ = a.Close() // A repeated close must not free b's slot.
	requireFull()
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}
