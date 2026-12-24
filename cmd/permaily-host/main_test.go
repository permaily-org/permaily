package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mdlayher/vsock"
)

// lockedBuffer is the host's output, read while it writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// vsockPorts returns n vsock ports free on the loopback context ID, or
// skips the test when the kernel offers no vsock loopback.
func vsockPorts(t *testing.T, n int) []uint32 {
	t.Helper()
	var ports []uint32
	for range n {
		ln, err := vsock.Listen(0, nil)
		if err != nil {
			t.Skipf("no vsock here: %v", err)
		}
		defer ln.Close()
		port := ln.Addr().(*vsock.Addr).Port
		c, err := vsock.Dial(vsock.Local, port, nil)
		if err != nil {
			t.Skipf("no vsock loopback here: %v", err)
		}
		_ = c.Close()
		ports = append(ports, port)
	}
	return ports
}

func freeTCP(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// dialVsock dials a port of the host as the enclave does, once the host
// listens on it.
func dialVsock(t *testing.T, port uint32) net.Conn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := vsock.Dial(vsock.Local, port, nil)
		if err == nil {
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			return c
		}
		if time.Now().After(deadline) {
			t.Fatalf("the host does not listen on vsock port %d: %v", port, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// connect sends a CONNECT for target and answers the proxy's status line.
func connect(t *testing.T, c net.Conn, target string) (string, *bufio.Reader) {
	t.Helper()
	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Status, r
}

// The host, run as main runs it, over a loopback vsock where the enclave
// is the loopback context ID: a public TCP port forwarded to the enclave's
// vsock port, the allowlisted CONNECT proxy, the vendor egress, the
// credentials endpoint and the enclave's log lines, each on its vsock
// port, and all of it stopped with its context.
func TestTheHostOverVsock(t *testing.T) {
	ports := vsockPorts(t, 5)
	enclavePort, egressPort, vendorPort, credsPort, logPort := ports[0], ports[1], ports[2], ports[3], ports[4]
	enclave, err := vsock.Listen(enclavePort, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enclave.Close()

	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			_, _ = io.WriteString(w, "imds-token")
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/" && r.Header.Get("X-aws-ec2-metadata-token") == "imds-token":
			_, _ = io.WriteString(w, "permaily-host-role\n")
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/permaily-host-role":
			_, _ = io.WriteString(w, `{"AccessKeyId":"AKIDHOST","SecretAccessKey":"s","Token":"t"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer imds.Close()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()

	public := freeTCP(t)
	out := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{
			"-enclave-cid", fmt.Sprint(vsock.Local),
			"-forward", fmt.Sprintf("%s=%d", public, enclavePort),
			"-egress-port", fmt.Sprint(egressPort),
			"-egress-allow", echo.Addr().String(),
			"-vendor-egress-port", fmt.Sprint(vendorPort),
			"-credentials-port", fmt.Sprint(credsPort),
			"-imds", imds.URL,
			"-log-port", fmt.Sprint(logPort),
		}, out, slog.New(slog.DiscardHandler))
	}()

	t.Run("credentials", func(t *testing.T) {
		c := dialVsock(t, credsPort)
		defer c.Close()
		_, _ = io.WriteString(c, "GET /credentials HTTP/1.1\r\nHost: host.vsock\r\nConnection: close\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ AccessKeyId string }
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || resp.StatusCode != http.StatusOK || got.AccessKeyId != "AKIDHOST" {
			t.Fatalf("%d %+v %v", resp.StatusCode, got, err)
		}
	})

	t.Run("a public port forwarded to the enclave", func(t *testing.T) {
		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := enclave.Accept()
			if err == nil {
				accepted <- c
			}
		}()
		var in net.Conn
		deadline := time.Now().Add(5 * time.Second)
		for in == nil {
			if in, err = net.Dial("tcp", public); err != nil && time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		defer in.Close()
		_ = in.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(in, "EHLO sender\r\n")
		var c net.Conn
		select {
		case c = <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatal("nothing reached the enclave")
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil || line != "EHLO sender\r\n" {
			t.Fatalf("the enclave read %q, %v", line, err)
		}
		_, _ = io.WriteString(c, "250 inbox\r\n")
		if line, err := bufio.NewReader(in).ReadString('\n'); err != nil || line != "250 inbox\r\n" {
			t.Fatalf("the sender read %q, %v", line, err)
		}
	})

	t.Run("egress to an allowed target", func(t *testing.T) {
		c := dialVsock(t, egressPort)
		defer c.Close()
		status, r := connect(t, c, echo.Addr().String())
		if !strings.HasPrefix(status, "200") {
			t.Fatalf("status %q", status)
		}
		_, _ = io.WriteString(c, "through\n")
		if line, err := r.ReadString('\n'); err != nil || line != "through\n" {
			t.Fatalf("read %q, %v", line, err)
		}
	})

	t.Run("egress to a target off the list", func(t *testing.T) {
		c := dialVsock(t, egressPort)
		defer c.Close()
		if status, _ := connect(t, c, "kms.us-east-2.amazonaws.com:443"); !strings.HasPrefix(status, "403") {
			t.Fatalf("status %q", status)
		}
	})

	t.Run("vendor egress to a name that is not public", func(t *testing.T) {
		c := dialVsock(t, vendorPort)
		defer c.Close()
		if status, _ := connect(t, c, "localhost:443"); !strings.HasPrefix(status, "403") {
			t.Fatalf("status %q", status)
		}
	})

	t.Run("the enclave's log lines", func(t *testing.T) {
		c := dialVsock(t, logPort)
		_, _ = io.WriteString(c, `{"msg":"from the enclave"}`+"\n")
		_ = c.Close()
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(out.String(), `enclave: {"msg":"from the enclave"}`+"\n") {
			if time.Now().After(deadline) {
				t.Fatalf("output %q", out.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code %d after the context ended", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop with its context")
	}
	closed(t, egressPort, vendorPort, credsPort, logPort)
	if c, err := net.Dial("tcp", public); err == nil {
		_ = c.Close()
		t.Fatal("the public port still listens after the host stopped")
	}
}

// closed fails the test unless every vsock port stops listening within
// five seconds: a server closed before it serves closes its listener when
// it starts.
func closed(t *testing.T, ports ...uint32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, port := range ports {
		for {
			c, err := vsock.Dial(vsock.Local, port, nil)
			if err != nil {
				break
			}
			_ = c.Close()
			if time.Now().After(deadline) {
				t.Fatalf("vsock port %d still listens after the host stopped", port)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// A port that cannot be listened on stops the host with exit code 1, and
// closes what it had opened.
func TestTheHostStopsWhenAVsockPortIsTaken(t *testing.T) {
	ports := vsockPorts(t, 3)
	taken, err := vsock.Listen(ports[2], nil)
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	public := freeTCP(t)
	code := run(context.Background(), []string{
		"-forward", public + "=1",
		"-egress-port", fmt.Sprint(ports[0]),
		"-vendor-egress-port", fmt.Sprint(ports[1]),
		"-credentials-port", fmt.Sprint(ports[2]),
		"-log-port", "0",
	}, io.Discard, slog.New(slog.DiscardHandler))
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	closed(t, ports[:2]...)
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", public)
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("the public port still listens after the host stopped")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Wrong flags and entries stop the host before it listens on anything.
func TestTheHostsFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"help", []string{"-h"}, 0},
		{"unknown flag", []string{"-port", "443"}, 2},
		{"port not a number", []string{"-egress-port", "proxy"}, 2},
		{"port past 32 bits", []string{"-log-port", "4294967296"}, 2},
		{"forward without a port", []string{"-forward", "127.0.0.1:0"}, 2},
		{"forward to a name", []string{"-forward", "127.0.0.1:0=https"}, 2},
		{"forward from an address that cannot be listened on", []string{"-forward", "127.0.0.1:99999=443"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A host that starts instead stops with this context, and answers 0.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if code := run(ctx, tc.args, io.Discard, slog.New(slog.DiscardHandler)); code != tc.code {
				t.Fatalf("exit code %d, want %d", code, tc.code)
			}
		})
	}
}
