package agent

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
)

// maxBody is the most a request may send.
const maxBody = 64 << 10

// handler answers on the agent's socket.
func (a *Agent) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+pathStatus, func(w http.ResponseWriter, _ *http.Request) {
		s := a.Status()
		reply(w, http.StatusOK, line{Type: lineStatus, Status: &s})
	})
	mux.HandleFunc("POST "+pathUnlock, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Passphrase string `json:"passphrase"`
		}
		if !decode(w, r, &in) {
			return
		}
		passphrase := []byte(in.Passphrase)
		err := a.Unlock(passphrase)
		clear(passphrase)
		if err != nil {
			refuse(w, err)
			return
		}
		reply(w, http.StatusOK, line{Type: lineOK})
	})
	mux.HandleFunc("POST "+pathLock, func(w http.ResponseWriter, _ *http.Request) {
		a.Lock()
		reply(w, http.StatusOK, line{Type: lineOK})
	})
	mux.HandleFunc("POST "+pathStop, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, line{Type: lineOK})
		go a.Stop()
	})
	mux.HandleFunc("POST "+pathSession, a.serveSession)
	return a.guard(mux)
}

// guard refuses a caller the system says is another user. The socket's
// directory already keeps other users out; this says so again for one that
// got in anyway.
func (a *Agent) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := callerOf(r); c.UID >= 0 && os.Getuid() >= 0 && c.UID != os.Getuid() {
			refuse(w, fail(CodeRefused, "the agent serves only its own user"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// callerOf is the process on the other end of r's connection.
func callerOf(r *http.Request) Caller {
	if c, ok := r.Context().Value(connKey{}).(net.Conn); ok {
		return PeerCaller(c)
	}
	return unknownCaller
}

// serveSession answers a request for a session: a line each time it starts
// to wait, then the session's socket or the refusal. The response then
// stays open for as long as the session lasts.
func (a *Agent) serveSession(w http.ResponseWriter, r *http.Request) {
	var in sessionBody
	if !decode(w, r, &in) {
		return
	}
	// The body is read to its end, so the server notices when the caller
	// hangs up and ends the request's context, and with it the session.
	_, _ = io.Copy(io.Discard, r.Body)

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	flusher, _ := w.(http.Flusher)
	var mu sync.Mutex
	send := func(l line) {
		mu.Lock()
		defer mu.Unlock()
		_ = enc.Encode(l)
		if flusher != nil {
			flusher.Flush()
		}
	}

	s, err := a.request(r.Context(), in.decode(), callerOf(r), func(st State) {
		until := st.Until
		send(line{Type: lineState, State: st.For, Until: &until})
	})
	if err != nil {
		send(errorLine(lineError, err))
		return
	}
	send(line{Type: lineSession, ID: s.info.ID, Socket: s.socket})
	<-s.done
	if r.Context().Err() == nil && s.ended != nil {
		send(errorLine(lineEnded, s.ended))
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		refuse(w, fail(CodeBadRequest, "the request is not what the agent reads: %v", err))
		return false
	}
	return true
}

func reply(w http.ResponseWriter, status int, l line) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(l)
}

func refuse(w http.ResponseWriter, err error) {
	e := asError(err)
	status := http.StatusForbidden
	switch e.Code {
	case CodeBadRequest:
		status = http.StatusBadRequest
	case CodeNoEntry, CodeNoVault:
		status = http.StatusNotFound
	case CodeWrongPassphrase:
		status = http.StatusUnauthorized
	case CodeTimeout:
		status = http.StatusGatewayTimeout
	case CodeStopping, CodeUnreachable:
		status = http.StatusServiceUnavailable
	case CodeInternal:
		status = http.StatusInternalServerError
	}
	reply(w, status, errorLine(lineError, e))
}
