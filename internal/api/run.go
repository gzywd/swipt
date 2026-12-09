package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/swipt-automation/swipt/internal/automation"
)

// RunPath is a shortcut-friendly entry point: one HTTP request, one piece of
// JavaScript, one result. It is meant for apps and shortcuts running on the same
// device, and is published on the loopback address only.
const (
	RunPath           = "/run"
	runDefaultTimeout = 30 * time.Second
	runMaximumTimeout = 5 * time.Minute
	runMaximumBody    = 1 << 20
)

type runRequest struct {
	Code      string  `json:"code"`
	TimeoutMs float64 `json:"timeoutMs"`
}

type runResponse struct {
	OK     bool   `json:"ok"`
	Result string `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (s *Server) serveRun(w http.ResponseWriter, r *http.Request, credential *Credential) {
	if credential != nil {
		token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !isBearer {
			token = r.URL.Query().Get("token")
		}
		if !credential.authorized(token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="swipt"`)
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
	}
	request, err := readRunRequest(r)
	if err != nil {
		writeRunResponse(w, http.StatusBadRequest, runResponse{Error: err.Error()})
		return
	}
	result, err := s.runScript(r.Context(), request)
	if err != nil {
		writeRunResponse(w, http.StatusOK, runResponse{Result: result, Error: err.Error()})
		return
	}
	writeRunResponse(w, http.StatusOK, runResponse{OK: true, Result: result})
}

func readRunRequest(r *http.Request) (*runRequest, error) {
	request := &runRequest{}
	switch r.Method {
	case http.MethodGet:
		request.Code = r.URL.Query().Get("code")
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, runMaximumBody))
		if err != nil {
			return nil, E.Cause(err, "read request body")
		}
		if strings.Contains(r.Header.Get("Content-Type"), "json") {
			if err = json.Unmarshal(body, request); err != nil {
				return nil, E.Cause(err, "decode request body")
			}
		} else {
			request.Code = string(body)
		}
	default:
		return nil, E.New("method ", r.Method, " is not supported, use GET or POST")
	}
	if strings.TrimSpace(request.Code) == "" {
		return nil, E.New("code is required")
	}
	if request.TimeoutMs < 0 {
		return nil, E.New("timeoutMs must not be negative")
	}
	return request, nil
}

func (s *Server) runScript(ctx context.Context, request *runRequest) (string, error) {
	timeout := runDefaultTimeout
	if request.TimeoutMs > 0 {
		timeout = time.Duration(float64(time.Millisecond) * request.TimeoutMs)
	}
	if timeout > runMaximumTimeout {
		timeout = runMaximumTimeout
	}
	repl, err := s.runREPL()
	if err != nil {
		return "", err
	}
	s.runLock.Lock()
	defer s.runLock.Unlock()
	var text []string
	err = repl.Execute(ctx, automation.Script{Code: request.Code}, timeout, func(output automation.Output) {
		if output.Kind != automation.OutputImage {
			text = append(text, output.Text)
		}
	})
	result := strings.Join(text, "\n")
	if err != nil {
		failure, isFailure := automation.ScriptFailure(err)
		if isFailure {
			return result, E.New(failure.Describe())
		}
		return result, err
	}
	return result, nil
}

func (s *Server) runREPL() (*automation.REPL, error) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.closed {
		return nil, errStopped
	}
	if s.runRepl == nil {
		if s.options.Swiplets == nil {
			return nil, E.New("the JavaScript runtime is not available")
		}
		s.runRepl = s.options.Swiplets.NewREPL(s.options.Dialog)
	}
	return s.runRepl, nil
}

func writeRunResponse(w http.ResponseWriter, status int, response runResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response)
}
