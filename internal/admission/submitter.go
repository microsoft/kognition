// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kognition-ai/kognition/api/v1alpha1"
)

// SubmittedByAnnotation records who submitted a WorkflowRun or authored the request a Solution
// carries out. Admission sets it from the authenticated requester, so the value is not the
// caller's to choose, and it never changes afterwards. A Solution's author is copied onto the
// WorkflowRun the controller starts for it, which is the only time the controller may supply the
// value.
const SubmittedByAnnotation = "kognition.dev/submitted-by"

// CreatedByAnnotation records who created an AgentJob or an AgentInstance, by the same rules. An
// AgentJob's creator is copied by the controller onto the instance it starts, which is the only time
// the controller may supply it; an instance the controller starts for anything else (an Agent's
// replicas, a job that predates the annotation) records the controller as its creator, and an
// instance created before the annotation existed can never be given one.
//
// It is a different key from SubmittedByAnnotation on purpose. Nothing guarded
// kognition.dev/submitted-by on an AgentInstance before, so a value there may be whatever its
// creator chose; reading a new key means no such value is ever taken for a platform stamp, and an
// instance that has none resolves as having an owner nobody can name.
const CreatedByAnnotation = "kognition.dev/created-by"

const maxSubmittedByLength = 512

func submitterKind(kind string) bool {
	return kind == "WorkflowRun" || kind == "Solution" || kind == "AgentInstance" || kind == "AgentJob"
}

func submitterOperation(op Operation) bool { return op == OperationCreate || op == OperationUpdate }

// submittedObject is a WorkflowRun, a Solution, an AgentJob or an AgentInstance seen through the
// part this file cares about: its annotations, and for a Solution what it asks to start.
type submittedObject struct {
	kind     string
	meta     *v1alpha1.ObjectMeta
	solution *v1alpha1.Solution
	run      *v1alpha1.WorkflowRun
	instance *v1alpha1.AgentInstance
	job      *v1alpha1.AgentJob
}

func parseSubmitted(kind string, raw []byte) (*submittedObject, error) {
	switch kind {
	case "WorkflowRun":
		var run v1alpha1.WorkflowRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return nil, err
		}
		return &submittedObject{kind: kind, meta: &run.ObjectMeta, run: &run}, nil
	case "Solution":
		var solution v1alpha1.Solution
		if err := json.Unmarshal(raw, &solution); err != nil {
			return nil, err
		}
		return &submittedObject{kind: kind, meta: &solution.ObjectMeta, solution: &solution}, nil
	case "AgentInstance":
		var instance v1alpha1.AgentInstance
		if err := json.Unmarshal(raw, &instance); err != nil {
			return nil, err
		}
		return &submittedObject{kind: kind, meta: &instance.ObjectMeta, instance: &instance}, nil
	case "AgentJob":
		var job v1alpha1.AgentJob
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, err
		}
		return &submittedObject{kind: kind, meta: &job.ObjectMeta, job: &job}, nil
	}
	return nil, fmt.Errorf("%s does not record a submitter", kind)
}

// key is the annotation that records who made the object: the creator of a job or an instance, the
// submitter of a run or the author of a Solution.
func (o *submittedObject) key() string {
	if o.instance != nil || o.job != nil {
		return CreatedByAnnotation
	}
	return SubmittedByAnnotation
}

func (o *submittedObject) submitter() (string, bool) {
	value, ok := o.meta.Annotations[o.key()]
	return value, ok
}

func (o *submittedObject) marshal() ([]byte, error) {
	switch {
	case o.solution != nil:
		return json.Marshal(o.solution)
	case o.instance != nil:
		return json.Marshal(o.instance)
	case o.job != nil:
		return json.Marshal(o.job)
	}
	return json.Marshal(o.run)
}

// startsDifferentWork reports whether a Solution update asks for something other
// than what the stored Solution already starts. Only then does the editor become
// its author; the same rule decides when the author of a changed target is
// reviewed again (SolutionTargetAuthorizer).
func (o *submittedObject) startsDifferentWork(previous *submittedObject) bool {
	return o.solution != nil && previous != nil && previous.solution != nil && !sameExecution(previous.solution.Spec, o.solution.Spec)
}

func parsePrevious(req *Request) (*submittedObject, error) {
	if len(req.OldObject) == 0 {
		return nil, nil
	}
	return parseSubmitted(req.Kind, req.OldObject)
}

// SubmitterStamper records the authenticated requester as the submitter of a
// WorkflowRun, the author of a Solution, the creator of an AgentJob and the creator of an
// AgentInstance, and keeps it from being changed.
type SubmitterStamper struct{ controllerUsername string }

// NewSubmitterStamper takes the controller's authenticated username. Only the
// controller may supply a submitter itself (the Solution's author, copied onto the
// run it starts); with no controller configured nobody may.
func NewSubmitterStamper(controllerUsername string) *SubmitterStamper {
	return &SubmitterStamper{controllerUsername: controllerUsername}
}

func (*SubmitterStamper) Name() string { return "submitter-stamper" }

func (*SubmitterStamper) Handles(kind string, op Operation) bool {
	return submitterKind(kind) && submitterOperation(op)
}

func (s *SubmitterStamper) isController(user string) bool {
	return s.controllerUsername != "" && user == s.controllerUsername
}

// want is the value the annotation must carry, and whether it must be present.
func (s *SubmitterStamper) want(req *Request, current, previous *submittedObject) (string, bool) {
	user := req.UserInfo.Username
	if req.Operation == OperationCreate {
		switch {
		case s.isController(user) && current.instance != nil:
			// What the controller starts for a person (an AgentJob's instance) carries that person,
			// which the job's own stamp vouches for; anything else it starts is its own.
			if value, ok := current.submitter(); ok {
				return value, true
			}
			return user, true
		case s.isController(user):
			return current.submitter()
		case user == "":
			// An unauthenticated request cannot assert who it is.
			return "", false
		default:
			return user, true
		}
	}
	if user != "" && !s.isController(user) && current.startsDifferentWork(previous) {
		return user, true
	}
	if previous == nil {
		return "", false
	}
	return previous.submitter()
}

func (s *SubmitterStamper) Mutate(_ context.Context, req *Request) *Response {
	current, err := parseSubmitted(req.Kind, req.Object)
	if err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("invalid %s: %v", req.Kind, err)}
	}
	var previous *submittedObject
	if req.Operation == OperationUpdate {
		if previous, err = parsePrevious(req); err != nil {
			return &Response{Allowed: false, Reason: fmt.Sprintf("invalid existing %s: %v", req.Kind, err)}
		}
	}
	want, wanted := s.want(req, current, previous)
	have, had := current.submitter()
	if had == wanted && have == want {
		return &Response{Allowed: true}
	}
	if wanted {
		if current.meta.Annotations == nil {
			current.meta.Annotations = map[string]string{}
		}
		current.meta.Annotations[current.key()] = want
	} else {
		delete(current.meta.Annotations, current.key())
	}
	patched, err := current.marshal()
	if err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("marshal %s: %v", req.Kind, err)}
	}
	return &Response{Allowed: true, Patch: patched}
}

// SubmitterGuard refuses an object whose recorded submitter is not what admission
// would have written. The stamper normally makes that true; the guard is what holds
// when another mutating webhook ran after it or the request skipped it.
type SubmitterGuard struct{ controllerUsername string }

func NewSubmitterGuard(controllerUsername string) *SubmitterGuard {
	return &SubmitterGuard{controllerUsername: controllerUsername}
}

func (*SubmitterGuard) Name() string { return "submitter-guard" }

func (*SubmitterGuard) Handles(kind string, op Operation) bool {
	return submitterKind(kind) && submitterOperation(op)
}

func (g *SubmitterGuard) Validate(_ context.Context, req *Request) *Response {
	current, err := parseSubmitted(req.Kind, req.Object)
	if err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("invalid %s: %v", req.Kind, err)}
	}
	have, has := current.submitter()
	user := req.UserInfo.Username
	isController := g.controllerUsername != "" && user == g.controllerUsername

	if req.Operation == OperationCreate {
		switch {
		case !has:
			return &Response{Allowed: true}
		case len(have) > maxSubmittedByLength:
			return &Response{Allowed: false, Reason: fmt.Sprintf("%s is too long", current.key())}
		case isController, user != "" && have == user:
			return &Response{Allowed: true}
		}
		return &Response{Allowed: false, Reason: fmt.Sprintf("%s is set by the platform and cannot be provided", current.key())}
	}

	previous, err := parsePrevious(req)
	if err != nil {
		return &Response{Allowed: false, Reason: fmt.Sprintf("invalid existing %s: %v", req.Kind, err)}
	}
	var old string
	var hadOld bool
	if previous != nil {
		old, hadOld = previous.submitter()
	}
	if has == hadOld && have == old {
		return &Response{Allowed: true}
	}
	if has && user != "" && !isController && have == user && current.startsDifferentWork(previous) {
		return &Response{Allowed: true}
	}
	return &Response{Allowed: false, Reason: fmt.Sprintf("%s cannot change after it is recorded", current.key())}
}
