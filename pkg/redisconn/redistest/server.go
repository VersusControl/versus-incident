// Package redistest is a small Redis server for tests. It runs in the test
// process, so a test can take it down and bring it back on the same address.
package redistest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Server holds plain string keys and knows only the commands Versus sends.
type Server struct {
	listener net.Listener

	mu       sync.Mutex
	down     bool
	silent   bool
	password string
	keys     map[string]string
	conns    map[net.Conn]bool
	asked    map[string]int
}

// New starts a server that is up. It ends with the test.
func New(t testing.TB) *Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{listener: listener, keys: map[string]string{}, conns: map[net.Conn]bool{}, asked: map[string]int{}}
	go s.accept() // safego:allow a test server; a panic should end the test
	t.Cleanup(func() {
		_ = listener.Close()
		s.Down()
	})
	return s
}

// Addr is the host and port of the server.
func (s *Server) Addr() string { return s.listener.Addr().String() }

// Port is the port of the server.
func (s *Server) Port() int { return s.listener.Addr().(*net.TCPAddr).Port }

// Down closes every connection, and each new one at once.
func (s *Server) Down() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = true
	for conn := range s.conns {
		_ = conn.Close()
	}
}

// Up answers again, with the keys it had.
func (s *Server) Up() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down, s.silent = false, false
}

// Silence keeps connections open and answers nothing.
func (s *Server) Silence() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silent = true
}

// SetPassword asks new connections for a password.
func (s *Server) SetPassword(password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.password = password
}

// Set stores a key.
func (s *Server) Set(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[key] = value
}

// Get returns a key, or "" when the server has none.
func (s *Server) Get(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[key]
}

// Asked is how often the server received a command.
func (s *Server) Asked(command string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[command]
}

func (s *Server) accept() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		if !s.take(conn) {
			_ = conn.Close()
			continue
		}
		go s.serve(conn) // safego:allow a test server; a panic should end the test
	}
}

func (s *Server) take(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.down {
		s.conns[conn] = true
	}
	return !s.down
}

func (s *Server) serve(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()
	reader, allowed := bufio.NewReader(conn), false
	for {
		args, err := readCommand(reader)
		if err != nil {
			return
		}
		if answer := s.answer(args, &allowed); answer != "" {
			if _, err := io.WriteString(conn, answer); err != nil {
				return
			}
		}
	}
}

func (s *Server) answer(args []string, allowed *bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	command := strings.ToLower(args[0])
	s.asked[command]++
	if s.silent {
		return ""
	}
	switch {
	case command == "hello":
		return "-ERR unknown command 'hello'\r\n"
	case command == "auth":
		if s.password == "" {
			return "-ERR AUTH <password> called without any password configured for the default user. Are you sure your configuration is correct?\r\n"
		}
		if args[len(args)-1] != s.password {
			return "-WRONGPASS invalid username-password pair or user is disabled.\r\n"
		}
		*allowed = true
		return "+OK\r\n"
	case s.password != "" && !*allowed:
		return "-NOAUTH Authentication required.\r\n"
	}
	switch command {
	case "ping":
		return "+PONG\r\n"
	case "set":
		s.keys[args[1]] = args[2]
		return "+OK\r\n"
	case "get":
		value, ok := s.keys[args[1]]
		if !ok {
			return "$-1\r\n"
		}
		return bulk(value)
	case "del":
		removed := 0
		for _, key := range args[1:] {
			if _, ok := s.keys[key]; ok {
				delete(s.keys, key)
				removed++
			}
		}
		return ":" + strconv.Itoa(removed) + "\r\n"
	case "scan":
		prefix := strings.TrimSuffix(args[3], "*")
		var found []string
		for key := range s.keys {
			if strings.HasPrefix(key, prefix) {
				found = append(found, bulk(key))
			}
		}
		return "*2\r\n" + bulk("0") + fmt.Sprintf("*%d\r\n", len(found)) + strings.Join(found, "")
	}
	return "-ERR unknown command '" + command + "'\r\n"
}

func bulk(value string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(value), value) }

func readCommand(reader *bufio.Reader) ([]string, error) {
	count, err := readLength(reader, '*')
	if err != nil {
		return nil, err
	}
	if count < 1 {
		return nil, io.ErrUnexpectedEOF
	}
	args := make([]string, count)
	for i := range args {
		length, err := readLength(reader, '$')
		if err != nil {
			return nil, err
		}
		data := make([]byte, length+2)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		args[i] = string(data[:length])
	}
	return args, nil
}

func readLength(reader *bufio.Reader, kind byte) (int, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return 0, err
	}
	if line[0] != kind {
		return 0, fmt.Errorf("unexpected line %q", line)
	}
	return strconv.Atoi(strings.TrimSpace(line[1:]))
}
