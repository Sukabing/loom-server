package main

import (
	"net"
	"sync"
)

// 在读请求头之前控制活动连接数量，包括空闲、慢请求及已升级的连接。
type limitedListener struct {
	net.Listener
	active chan struct{}
	done   chan struct{}
	close  sync.Once
}

func newLimitedListener(listener net.Listener, max int) *limitedListener {
	return &limitedListener{Listener: listener, active: make(chan struct{}, max), done: make(chan struct{})}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	select {
	case l.active <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}

	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.active
		return nil, err
	}
	return &limitedConn{Conn: conn, release: func() { <-l.active }}, nil
}

func (l *limitedListener) Close() error {
	l.close.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitedConn struct {
	net.Conn
	release func()
	close   sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.close.Do(c.release)
	return err
}
