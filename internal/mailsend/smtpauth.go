package mailsend

import (
	"errors"
	"net/smtp"
)

// errInsecureLogin carries the same words as smtp.PlainAuth's refusal.
var errInsecureLogin = errors.New("unencrypted connection")

// loginAuth is the LOGIN mechanism, which net/smtp lacks and gomail keeps to itself. Like
// smtp.PlainAuth, it sends the password only over TLS or to this machine.
type loginAuth struct{ user, pass, host string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	local := server.Name == "localhost" || server.Name == "127.0.0.1" || server.Name == "::1"
	if (!server.TLS && !local) || server.Name != a.host {
		return "", nil, errInsecureLogin
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(prompt []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch string(prompt) {
	case "Username:":
		return []byte(a.user), nil
	case "Password:":
		return []byte(a.pass), nil
	}
	return nil, errors.New("unexpected sign-in prompt")
}
