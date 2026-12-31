// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pluginlistener

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"istio.io/istio/pkg/test/util/assert"
)

func TestNewListenerSocketMode(t *testing.T) {
	f := filepath.Join(t.TempDir(), "test")
	l, err := NewListener(f)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer l.Close()
	fi, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("expected a socket, got mode %v", fi.Mode())
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected socket permissions 0600, got %#o", perm)
	}
}

func TestPeerUID(t *testing.T) {
	f := filepath.Join(t.TempDir(), "test")
	l, err := Listen("unix", f)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	client, err := net.Dial("unix", f)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := l.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	uid, err := peerUID(server)
	if err != nil {
		t.Fatal(err)
	}
	if int(uid) != os.Getuid() {
		t.Fatalf("expected peer uid %d, got %d", os.Getuid(), uid)
	}
}

// acceptOnce runs Accept in the background and returns its result channel.
func acceptOnce(l *Listener) <-chan net.Conn {
	ch := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			close(ch)
			return
		}
		ch <- c
	}()
	return ch
}

func TestNewListenerRejectsNonRootPeer(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("test needs a non-root uid")
	}
	f := filepath.Join(t.TempDir(), "test")
	l, err := NewListener(f)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer l.Close()
	accepted := acceptOnce(l)

	client, err := net.Dial("unix", f)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	// The listener closes the connection without handing it to the caller.
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected the listener to close the connection, got %v", err)
	}
	select {
	case c := <-accepted:
		if c != nil {
			c.Close()
		}
		t.Fatal("Accept returned a connection from a non-root peer")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestListenerAcceptsAllowedPeer(t *testing.T) {
	f := filepath.Join(t.TempDir(), "test")
	l, err := NewListener(f)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer l.Close()
	// Allow the uid of this test, the way the default check allows root.
	l.checkPeer = func(c *net.UnixConn) error {
		uid, err := peerUID(c)
		if err != nil {
			return err
		}
		if int(uid) != os.Getuid() {
			return fmt.Errorf("unexpected uid %d", uid)
		}
		return nil
	}
	accepted := acceptOnce(l)

	client, err := net.Dial("unix", f)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case c := <-accepted:
		if c == nil {
			t.Fatal("Accept failed")
		}
		c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return the allowed connection")
	}
}

func TestRootUIDOnly(t *testing.T) {
	cases := []struct {
		uid     uint32
		allowed bool
	}{
		{uid: 0, allowed: true},
		{uid: 1000, allowed: false},
	}
	for _, tt := range cases {
		t.Run(fmt.Sprint(tt.uid), func(t *testing.T) {
			if err := rootUIDOnly(tt.uid); (err == nil) != tt.allowed {
				t.Fatalf("rootUIDOnly(%d) = %v, want allowed=%v", tt.uid, err, tt.allowed)
			}
		})
	}
}

// After a rejected connection, Accept keeps going and returns the next allowed one.
func TestListenerAcceptsAfterRejectedPeer(t *testing.T) {
	f := filepath.Join(t.TempDir(), "test")
	l, err := NewListener(f)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer l.Close()
	checks := 0
	l.checkPeer = func(*net.UnixConn) error {
		checks++
		if checks == 1 {
			return fmt.Errorf("first peer rejected")
		}
		return nil
	}
	accepted := acceptOnce(l)

	rejected, err := net.Dial("unix", f)
	if err != nil {
		t.Fatal(err)
	}
	defer rejected.Close()
	_ = rejected.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := rejected.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("expected the listener to close the first connection, got %v", err)
	}

	allowed, err := net.Dial("unix", f)
	if err != nil {
		t.Fatal(err)
	}
	defer allowed.Close()
	select {
	case c := <-accepted:
		if c == nil {
			t.Fatal("Accept failed")
		}
		defer c.Close()
		// the returned connection is the second one: data from it arrives
		if _, err := allowed.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); err != nil {
			t.Fatalf("expected to read from the second connection: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return the second connection")
	}
	assert.Equal(t, checks, 2)
}

func TestNewListenerAcceptsRootPeer(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("test needs root")
	}
	f := filepath.Join(t.TempDir(), "test")
	l, err := NewListener(f)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer l.Close()
	accepted := acceptOnce(l)

	client, err := net.Dial("unix", f)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case c := <-accepted:
		if c == nil {
			t.Fatal("Accept failed")
		}
		c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return the root connection")
	}
}
