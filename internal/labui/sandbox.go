package labui

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/jsonkeys"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func postSandbox(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024))
	if err != nil {
		replyError(w, http.StatusBadRequest, "Invalid sandbox body.")
		return
	}
	policy, scenario, actions, valid := decodeSandbox(body)
	if !valid {
		replyError(w, http.StatusBadRequest, "Invalid sandbox body.")
		return
	}
	view, err := router.Explore(policy, scenario, actions)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	reply(w, http.StatusOK, view)
}

func decodeSandbox(body []byte) (policy, scenario string, actions []router.SandboxAction, valid bool) {
	var request map[string]json.RawMessage
	var steps []map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || jsonkeys.Check(body, false) != nil ||
		len(request) != 3 || !choice(request, "policy", &policy, policies...) ||
		!field(request, "scenario", &scenario) || !field(request, "actions", &steps) || len(steps) > 200 {
		return "", "", nil, false
	}
	actions = make([]router.SandboxAction, len(steps))
	for i, step := range steps {
		a := &actions[i]
		if !field(step, "type", &a.Type) {
			return "", "", nil, false
		}
		switch a.Type {
		case "next":
			valid = len(step) == 2 && field(step, "class", &a.Class)
		case "finish", "fail":
			valid = len(step) == 2 && field(step, "worker", &a.Worker)
		case "speed", "cpu", "member":
			valid = len(step) == 3 && field(step, "worker", &a.Worker) && field(step, "value", &a.Value)
		case "advance":
			valid = len(step) == 1
		default:
			valid = false
		}
		if !valid {
			return "", "", nil, false
		}
	}
	return policy, scenario, actions, true
}
