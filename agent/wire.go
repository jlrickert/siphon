package agent

import (
	"time"

	"github.com/jlrickert/siphon/engine"
)

// The agent's socket speaks HTTP. Every response is JSON lines (NDJSON),
// and every line has a "type":
//
//	POST /v1/session  {"entry","target","database","tool_socket","purpose"}
//	                  -> {"type":"state","state":"locked"|"asking","until":T} while it waits,
//	                     then {"type":"session","id":ID,"socket":PATH}
//	                     or {"type":"error","code":C,"message":M}.
//	                  The session lasts while the response stays open, and
//	                  ends when the caller closes it ({"type":"ended",...} is
//	                  the last line when the agent ended it).
//	GET  /v1/status   -> {"type":"status","status":{...}}
//	POST /v1/unlock   {"passphrase"} -> {"type":"ok"}
//	POST /v1/lock     -> {"type":"ok"}
//	POST /v1/stop     -> {"type":"ok"}
//
// An error is {"type":"error",...} with an HTTP status that is not a
// success, except on /v1/session once its stream has begun.
const (
	pathSession = "/v1/session"
	pathStatus  = "/v1/status"
	pathUnlock  = "/v1/unlock"
	pathLock    = "/v1/lock"
	pathStop    = "/v1/stop"
)

// The types of a response's lines.
const (
	lineState   = "state"
	lineSession = "session"
	lineError   = "error"
	lineEnded   = "ended"
	lineStatus  = "status"
	lineOK      = "ok"
)

// line is one line of a response.
type line struct {
	Type string `json:"type"`

	State WaitingFor `json:"state,omitempty"`
	Until *time.Time `json:"until,omitempty"`

	ID     string `json:"id,omitempty"`
	Socket string `json:"socket,omitempty"`

	Code    Code   `json:"code,omitempty"`
	Message string `json:"message,omitempty"`

	Status *Status `json:"status,omitempty"`
}

func errorLine(kind string, err error) line {
	e := asError(err)
	return line{Type: kind, Code: e.Code, Message: e.Message}
}

// sessionBody is a request for a session, as it is sent.
type sessionBody struct {
	Entry      string     `json:"entry"`
	Target     targetBody `json:"target"`
	Database   string     `json:"database,omitempty"`
	ToolSocket string     `json:"tool_socket,omitempty"`
	Purpose    string     `json:"purpose,omitempty"`
}

// targetBody is the part of a target the agent reads: its address and how
// it is reached. A credential is never sent.
type targetBody struct {
	Name   string      `json:"name,omitempty"`
	Kind   engine.Kind `json:"kind"`
	Host   string      `json:"host,omitempty"`
	Port   int         `json:"port,omitempty"`
	Socket string      `json:"socket,omitempty"`
	Path   string      `json:"path,omitempty"`
	User   string      `json:"user"`
	Via    *viaBody    `json:"via,omitempty"`
}

type viaBody struct {
	Host         string           `json:"host"`
	Port         int              `json:"port,omitempty"`
	User         string           `json:"user,omitempty"`
	ConfigFile   string           `json:"config_file,omitempty"`
	IdentityFile string           `json:"identity_file,omitempty"`
	Client       engine.SSHClient `json:"client,omitempty"`
}

func encodeRequest(r SessionRequest) sessionBody {
	t := r.Target
	b := sessionBody{
		Entry: r.Entry, Database: r.Database, ToolSocket: r.ToolSocket, Purpose: r.Purpose,
		Target: targetBody{
			Name: t.Name, Kind: t.Kind, Host: t.Address.Host, Port: t.Address.Port,
			Socket: t.Address.Socket, Path: t.Address.Path, User: t.User,
		},
	}
	if !t.Via.IsZero() {
		b.Target.Via = &viaBody{
			Host: t.Via.Host, Port: t.Via.Port, User: t.Via.User,
			ConfigFile: t.Via.ConfigFile, IdentityFile: t.Via.IdentityFile, Client: t.Via.Client,
		}
	}
	return b
}

func (b sessionBody) decode() SessionRequest {
	t := engine.Target{
		Name: b.Target.Name, Kind: b.Target.Kind, User: b.Target.User,
		Address: engine.Address{Host: b.Target.Host, Port: b.Target.Port, Socket: b.Target.Socket, Path: b.Target.Path},
	}
	if v := b.Target.Via; v != nil {
		t.Via = engine.SSHRoute{Host: v.Host, Port: v.Port, User: v.User, ConfigFile: v.ConfigFile, IdentityFile: v.IdentityFile, Client: v.Client}
	}
	return SessionRequest{Entry: b.Entry, Target: t, Database: b.Database, ToolSocket: b.ToolSocket, Purpose: b.Purpose}
}
