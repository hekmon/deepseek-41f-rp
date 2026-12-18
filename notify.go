package main

import (
	"net"
	"os"
)

// notifier tells the service manager the state of the proxy (sd_notify(3)): READY=1, STOPPING=1
// and STATUS=. Its zero value tells nothing: the proxy started by hand, or in tests.
type notifier struct {
	// socket is the socket systemd named in NOTIFY_SOCKET (Type=notify); a name starting with @
	// is an abstract socket, which net handles.
	socket string
}

// takeNotifySocket returns the notifier of the socket systemd named in NOTIFY_SOCKET, and removes
// the variable from the environment before anything inherits it, as sd_notify does when asked
// (unset_environment): a program started from the proxy's environment would otherwise tell
// systemd how it exited, which systemd drops with a warning in the proxy's journal each time.
func takeNotifySocket() notifier {
	socket := os.Getenv("NOTIFY_SOCKET")
	_ = os.Unsetenv("NOTIFY_SOCKET")
	return notifier{socket: socket}
}

// notify sends state to the service manager, if it asked for it: one datagram, a no-op when
// NOTIFY_SOCKET named no socket.
func (n notifier) notify(state string) error {
	if n.socket == "" {
		return nil
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: n.socket, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.Write([]byte(state))
	return err
}
