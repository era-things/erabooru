//go:build !embeddings

package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestServeDrainsActiveHTTP(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	listener := &pipeListener{conn: serverConn, addr: serverConn.LocalAddr(), closed: make(chan struct{})}
	defer listener.Close()
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	router := gin.New()
	router.GET("/slow", func(c *gin.Context) {
		close(started)
		<-release
		c.String(http.StatusOK, "finished")
	})
	srv := Server{Router: router}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	serving := make(chan error, 1)
	go func() { serving <- srv.serve(ctx, listener) }()
	request := make(chan error, 1)
	go func() {
		if _, err := fmt.Fprint(clientConn, "GET /slow HTTP/1.1\r\nHost: local\r\n\r\n"); err != nil {
			request <- err
			return
		}
		resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
		if err != nil {
			request <- err
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err == nil && (resp.StatusCode != http.StatusOK || string(body) != "finished") {
			err = fmt.Errorf("unexpected response %d: %s", resp.StatusCode, body)
		}
		request <- err
	}()
	deadline := time.After(5 * time.Second)
	select {
	case <-started:
	case err := <-request:
		t.Fatalf("request exited early: %v", err)
	case <-deadline:
		t.Fatal("request did not start")
	}
	stop()
	select {
	case <-listener.closed:
	case <-deadline:
		t.Fatal("listener did not close")
	}
	select {
	case err := <-serving:
		t.Fatalf("server exited before handler finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	select {
	case err := <-request:
		if err != nil {
			t.Fatal(err)
		}
	case <-deadline:
		t.Fatal("request did not finish")
	}
	select {
	case err := <-serving:
		if err != nil {
			t.Fatal(err)
		}
	case <-deadline:
		t.Fatal("server did not stop after the request finished")
	}
}

type pipeListener struct {
	conn   net.Conn
	addr   net.Addr
	once   sync.Once
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	if conn := l.conn; conn != nil {
		l.conn = nil
		return conn, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *pipeListener) Addr() net.Addr { return l.addr }

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}
