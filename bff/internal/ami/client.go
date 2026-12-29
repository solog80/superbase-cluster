package ami

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// Config holds Asterisk Manager Interface (AMI) connection credentials.
type Config struct {
	Host     string
	Port     string
	Username string
	Secret   string
}

func (c Config) IsConfigured() bool {
	return c.Host != "" && c.Username != "" && c.Secret != ""
}

func (c Config) Address() string {
	port := c.Port
	if port == "" {
		port = "5039"
	}
	return net.JoinHostPort(c.Host, port)
}

// Client executes short-lived AMI ConfBridge control actions.
type Client struct {
	Config Config
}

func NewClient(cfg Config) *Client {
	return &Client{Config: cfg}
}

func (c *Client) ListParticipants(conference string) ([]map[string]string, error) {
	sess, err := dialSession(c.Config)
	if err != nil {
		return nil, err
	}
	defer sess.close()

	if err := sess.login(c.Config.Username, c.Config.Secret); err != nil {
		return nil, err
	}
	if err := sess.write(fmt.Sprintf("Action: ConfbridgeList\r\nConference: %s\r\n\r\n", conference)); err != nil {
		return nil, err
	}
	text, err := sess.readUntilAny([]string{"ConfbridgeListComplete", "Response: Error"}, 6*time.Second)
	if err != nil {
		return nil, err
	}
	if strings.Contains(text, "No active conferences") {
		return []map[string]string{}, nil
	}
	return ParseParticipants(text), nil
}

func (c *Client) OriginateIntoConference(channel, conference, bridgeProfile, userProfile, callerID string) error {
	sess, err := dialSession(c.Config)
	if err != nil {
		return err
	}
	defer sess.close()

	if err := sess.login(c.Config.Username, c.Config.Secret); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Action: Originate\r\n")
	fmt.Fprintf(&b, "Channel: %s\r\n", channel)
	fmt.Fprintf(&b, "Application: ConfBridge\r\n")
	fmt.Fprintf(&b, "Data: %s,%s,%s\r\n", conference, bridgeProfile, userProfile)
	if callerID != "" {
		fmt.Fprintf(&b, "CallerID: %s\r\n", callerID)
	}
	fmt.Fprintf(&b, "Async: true\r\n\r\n")

	resp, err := sess.sendAndReadResponse(b.String(), 6*time.Second)
	if err != nil {
		return err
	}
	if !strings.Contains(resp, "Response: Success") {
		return errors.New(strings.TrimSpace(resp))
	}
	return nil
}

func (c *Client) Hangup(channel string) error {
	sess, err := dialSession(c.Config)
	if err != nil {
		return err
	}
	defer sess.close()

	if err := sess.login(c.Config.Username, c.Config.Secret); err != nil {
		return err
	}
	resp, err := sess.sendAndReadResponse(fmt.Sprintf("Action: Hangup\r\nChannel: %s\r\n\r\n", channel), 6*time.Second)
	if err != nil {
		return err
	}
	if !strings.Contains(resp, "Response: Success") {
		return errors.New(strings.TrimSpace(resp))
	}
	return nil
}

func (c *Client) SetMuted(conference, channel string, muted bool) error {
	sess, err := dialSession(c.Config)
	if err != nil {
		return err
	}
	defer sess.close()

	if err := sess.login(c.Config.Username, c.Config.Secret); err != nil {
		return err
	}
	action := "ConfbridgeUnmute"
	if muted {
		action = "ConfbridgeMute"
	}
	cmd := fmt.Sprintf("Action: %s\r\nConference: %s\r\nChannel: %s\r\n\r\n", action, conference, channel)
	resp, err := sess.sendAndReadResponse(cmd, 6*time.Second)
	if err != nil {
		return err
	}
	if !strings.Contains(resp, "Response: Success") {
		return errors.New(strings.TrimSpace(resp))
	}
	return nil
}

// ParseParticipants parses an AMI ConfbridgeList event stream into participant maps.
func ParseParticipants(text string) []map[string]string {
	allowed := map[string]struct{}{
		"Channel":      {},
		"CallerIDNum":  {},
		"CallerIDName": {},
		"Muted":        {},
		"Admin":        {},
	}
	participants := make([]map[string]string, 0)
	var current map[string]string

	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, "\r\n ")
		if strings.HasPrefix(line, "Event: ConfbridgeListComplete") {
			if len(current) > 0 {
				participants = append(participants, current)
			}
			break
		}
		if strings.HasPrefix(line, "Event: ConfbridgeList") {
			if len(current) > 0 {
				participants = append(participants, current)
			}
			current = make(map[string]string)
			continue
		}
		if current == nil {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		if _, ok := allowed[k]; ok {
			current[k] = strings.TrimSpace(line[idx+1:])
		}
	}
	return participants
}

type session struct {
	conn net.Conn
	r    *bufio.Reader
}

func dialSession(cfg Config) (*session, error) {
	conn, err := net.DialTimeout("tcp", cfg.Address(), 4*time.Second)
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	return &session{conn: conn, r: bufio.NewReader(conn)}, nil
}

func (s *session) write(data string) error {
	_ = s.conn.SetWriteDeadline(time.Now().Add(4 * time.Second))
	_, err := s.conn.Write([]byte(data))
	return err
}

func (s *session) login(username, secret string) error {
	cmd := fmt.Sprintf("Action: Login\r\nUsername: %s\r\nSecret: %s\r\n\r\n", username, secret)
	resp, err := s.sendAndReadResponse(cmd, 6*time.Second)
	if err != nil {
		return err
	}
	if !strings.Contains(resp, "Response: Success") {
		return errors.New("AMI login failed")
	}
	return nil
}

func (s *session) sendAndReadResponse(action string, timeout time.Duration) (string, error) {
	if err := s.write(action); err != nil {
		return "", err
	}
	return s.readResponse(timeout)
}

func (s *session) readResponse(timeout time.Duration) (string, error) {
	_ = s.conn.SetReadDeadline(time.Now().Add(timeout))
	var buf strings.Builder
	for {
		line, err := s.r.ReadString('\n')
		if line != "" {
			buf.WriteString(line)
			text := buf.String()
			if idx := strings.Index(text, "Response:"); idx >= 0 {
				tail := text[idx:]
				if strings.Contains(tail, "\r\n\r\n") || strings.Contains(tail, "\n\n") {
					last := strings.LastIndex(text, "Response:")
					return text[last:], nil
				}
			}
		}
		if err != nil {
			return buf.String(), err
		}
	}
}

func (s *session) readUntilAny(markers []string, timeout time.Duration) (string, error) {
	_ = s.conn.SetReadDeadline(time.Now().Add(timeout))
	var buf strings.Builder
	for {
		line, err := s.r.ReadString('\n')
		if line != "" {
			buf.WriteString(line)
			text := buf.String()
			for _, m := range markers {
				if strings.Contains(text, m) {
					return text, nil
				}
			}
		}
		if err != nil {
			return buf.String(), err
		}
	}
}

func (s *session) close() {
	_ = s.write("Action: Logoff\r\n\r\n")
	_ = s.conn.Close()
}
