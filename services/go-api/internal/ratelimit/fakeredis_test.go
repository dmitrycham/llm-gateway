package ratelimit_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// What the fake Redis does.
const (
	redisOK      = iota
	redisRefuses // the dial fails
	redisHangs   // reads commands and never answers
	redisErrors  // answers every script with an error
)

// fakeRedis speaks enough RESP on net.Pipe: no port is bound. It does not run the script.
type fakeRedis struct {
	mu   sync.Mutex
	mode int
	// reply is the RESP answer of a script; empty allows.
	reply string
	// noScript answers EVALSHA with NOSCRIPT, as after SCRIPT FLUSH.
	noScript bool
	// scripts are the EVALSHA and EVAL commands received.
	scripts [][]string
	conns   []net.Conn
}

func newFakeRedis(t *testing.T) *fakeRedis {
	t.Helper()
	f := &fakeRedis{}
	t.Cleanup(f.close)
	return f
}

func (f *fakeRedis) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		_ = c.Close()
	}
}

func (f *fakeRedis) set(mode int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode = mode
}

func (f *fakeRedis) commands() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.scripts)
}

func (f *fakeRedis) dial(_ context.Context, _, _ string) (net.Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mode == redisRefuses {
		return nil, errors.New("connection refused")
	}
	server, client := net.Pipe()
	f.conns = append(f.conns, server, client)
	go f.serve(server)
	return client, nil
}

func (f *fakeRedis) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		command, err := readCommand(r)
		if err != nil {
			return
		}
		if answer := f.answer(command); answer != "" {
			if _, err := io.WriteString(conn, answer); err != nil {
				return
			}
		}
	}
}

func (f *fakeRedis) answer(command []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := strings.ToLower(command[0])
	script := name == "evalsha" || name == "eval"
	if script {
		f.scripts = append(f.scripts, command)
	}
	switch {
	case f.mode == redisHangs:
		return ""
	case name == "hello":
		return "-ERR unknown command 'HELLO'\r\n"
	case !script:
		return "+OK\r\n"
	case f.mode == redisErrors:
		return "-OOM command not allowed\r\n"
	case name == "evalsha" && f.noScript:
		return "-NOSCRIPT No matching script.\r\n"
	case f.reply != "":
		return f.reply
	}
	return "*2\r\n:0\r\n:0\r\n"
}

// readCommand reads one array of bulk strings.
func readCommand(r *bufio.Reader) ([]string, error) {
	number := func(prefix string) (int, error) {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), prefix)
		if !ok {
			return 0, fmt.Errorf("unexpected line %q", line)
		}
		return strconv.Atoi(rest)
	}
	n, err := number("*")
	if err != nil {
		return nil, err
	}
	command := make([]string, n)
	for i := range command {
		size, err := number("$")
		if err != nil {
			return nil, err
		}
		data := make([]byte, size+2)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
		command[i] = string(data[:size])
	}
	return command, nil
}
