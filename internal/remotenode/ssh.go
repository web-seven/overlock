package remotenode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const sshTimeout = 15 * time.Second

// sshClient runs shell scripts on a remote machine.
type sshClient struct {
	client *ssh.Client
}

// dial connects to m. It verifies the host key against m.HostKey, or accepts
// any key when that is empty, and returns the key of the machine.
func dial(ctx context.Context, m Machine) (*sshClient, string, error) {
	signer, err := ssh.ParsePrivateKey(m.PrivateKey)
	if err != nil {
		var passphrase *ssh.PassphraseMissingError
		if errors.As(err, &passphrase) {
			return nil, "", &Error{ReasonInvalidSSHKey, errors.New("the SSH key is protected with a passphrase, use a key without one")}
		}
		return nil, "", &Error{ReasonInvalidSSHKey, fmt.Errorf("invalid SSH key: %w", err)}
	}

	config := &ssh.ClientConfig{
		User:    m.User,
		Auth:    []ssh.AuthMethod{ssh.PublicKeys(signer)},
		Timeout: sshTimeout,
	}
	var trusted ssh.PublicKey
	if m.HostKey != "" {
		if trusted, _, _, _, err = ssh.ParseAuthorizedKey([]byte(m.HostKey)); err != nil {
			return nil, "", &Error{ReasonHostKeyMismatch, fmt.Errorf("invalid host key %q: %w", m.HostKey, err)}
		}
		// Ask for the type of the trusted key, as machines have several.
		config.HostKeyAlgorithms = hostKeyAlgorithms(trusted.Type())
	}
	var seen ssh.PublicKey
	config.HostKeyCallback = func(_ string, _ net.Addr, key ssh.PublicKey) error {
		seen = key
		if trusted != nil && !bytes.Equal(key.Marshal(), trusted.Marshal()) {
			return errHostKey
		}
		return nil
	}

	addr := net.JoinHostPort(m.Host, fmt.Sprint(m.Port))
	conn, err := (&net.Dialer{Timeout: sshTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, "", &Error{ReasonUnreachable, fmt.Errorf("cannot connect to %s: %w", addr, err)}
	}
	// The timeout of the configuration only covers dialing, which is done
	// here; bound the handshake as well.
	if err := conn.SetDeadline(time.Now().Add(sshTimeout)); err != nil {
		conn.Close()
		return nil, "", err
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		conn.Close()
		if errors.Is(err, errHostKey) || (trusted != nil && strings.Contains(err.Error(), "no common algorithm for host key")) {
			return nil, "", &Error{ReasonHostKeyMismatch, fmt.Errorf("the host key of %s is not the trusted one; if the machine was reinstalled, set spec.hostKey to its new key", m.Host)}
		}
		return nil, "", &Error{ReasonUnreachable, fmt.Errorf("SSH to %s@%s failed: %w", m.User, addr, err)}
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		c.Close()
		return nil, "", err
	}
	return &sshClient{client: ssh.NewClient(c, chans, reqs)}, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(seen))), nil
}

var errHostKey = errors.New("host key mismatch")

// hostKeyAlgorithms returns the signature algorithms of a host key type.
func hostKeyAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA}
	}
	return []string{keyType}
}

// script runs a shell script and returns its standard output. The script is
// passed on standard input, so secrets in it do not show up in process lists.
func (s *sshClient) script(ctx context.Context, script string) (string, error) {
	session, err := s.client.NewSession()
	if err != nil {
		return "", fmt.Errorf("failed to create SSH session: %w", err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdin = strings.NewReader(script)
	session.Stdout = &stdout
	session.Stderr = &stderr
	stop := context.AfterFunc(ctx, func() { s.client.Close() })
	defer stop()

	if err := session.Run("sh -s"); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("remote command stopped: %w", ctx.Err())
		}
		return stdout.String(), fmt.Errorf("remote command failed: %w: %s", err, lastLines(stderr.String(), 3))
	}
	return stdout.String(), nil
}

func (s *sshClient) Close() {
	s.client.Close()
}

// lastLines returns the last n non-empty lines of s in one line.
func lastLines(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "; ")
}
