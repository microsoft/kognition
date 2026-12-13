// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package webhook

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/kognition-ai/kognition/internal/actionrules"
	"github.com/kognition-ai/kognition/internal/requestid"
)

// The approval endpoints (the bearer-token and the delegated decision and reconciliation endpoints)
// are not API-server requests, so the audit log holds only the calls that were authorized and could
// still change the approval. Everything else, and why anything failed, is for the webhook's own log:
// one line per call, with where it came in, how it ended, which approval it was about and where it
// came from.
//
// A line never carries the person, the token, the groups or anything the body said. The person is in
// the audit log for the calls that matter; the credential is a secret; and a body is the caller's
// text. The approval's names are logged only after the shared rules have accepted them, so what is
// logged is bounded and printable whatever was sent. What an operator needs from a failure, the
// cause, is logged where it is known and the response keeps the neutral message.

// approvalTrace is what a handler learns about a call while it runs, for the line written at the end.
type approvalTrace struct {
	namespace, name string
	// reason says why a call was refused before the shared rules ran.
	reason string
	// refusal is the shared rules' refusal, when they refused it.
	refusal *actionrules.Error
	cause   error
	// credential is the kind of credential the call carried, for the counter. Empty is credentialNone.
	credential string
}

// The kinds of credential a call is counted under. They name a kind and never a caller: a metric
// label is not access controlled the way the audit log is.
const (
	// credentialNone is a call with no credential identified: none sent, a malformed request refused
	// before the credential was looked at, or an authentication that could not be asked.
	credentialNone = "none"
	// credentialRejected is a credential the cluster, or the webhook, did not accept.
	credentialRejected = "rejected"
	// credentialPerson is an authenticated username that is not a service account. It includes a
	// cluster administrator, who decides here because the action API refuses a wildcard grant.
	credentialPerson = "person"
	// credentialServiceAccount is an authenticated service account.
	credentialServiceAccount = "service-account"
	// credentialActionServer is the action server, relaying a person's decision.
	credentialActionServer = "action-server"
)

// noteServerCredential records what authenticating the action server's token came to: the server, a
// token that was refused (not the server's, or not valid), or no credential at all, which is counted
// as none, as it is on the bearer-token endpoints.
func (t *approvalTrace) noteServerCredential(refusal *actionrules.Error, authorization string) {
	switch {
	case refusal == nil:
		t.credential = credentialActionServer
	case bearerToken(authorization) == "":
		t.credential = credentialNone
	case refusal.Kind == actionrules.KindUnauthenticated || refusal.Kind == actionrules.KindForbidden:
		t.credential = credentialRejected
	}
}

// bearerCredential classifies an authenticated username.
func bearerCredential(username string) string {
	if strings.HasPrefix(username, "system:serviceaccount:") {
		return credentialServiceAccount
	}
	return credentialPerson
}

var (
	approvalRequestsOnce sync.Once
	approvalRequestsVec  *prometheus.CounterVec
	approvalLastVec      *prometheus.GaugeVec
)

// approvalLastRequest is the Unix time of the last call to an approval endpoint, by endpoint, channel
// and kind of credential. The retirement of the bearer-token endpoints asks whether anyone called in a
// period, which a counter cannot answer: a series starts at its first call, and a pod idle for months
// still exposes its old total. The timestamp can.
func approvalLastRequest() *prometheus.GaugeVec {
	approvalRequests()
	return approvalLastVec
}

// approvalRequests counts every call to an approval endpoint by the endpoint, the channel, the kind of
// credential and the status. It says how often and with what result; approvalLastRequest says when
// (ADR-0035, OD-7g). Both are registered where the controller's metrics endpoint serves them.
func approvalRequests() *prometheus.CounterVec {
	approvalRequestsOnce.Do(func() {
		approvalRequestsVec = prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kognition_runtime_approval_requests_total",
			Help: "Calls to the runtime approval endpoints by endpoint, channel (bearer-token or action-api), kind of credential and HTTP status.",
		}, []string{"endpoint", "channel", "credential", "code"})
		approvalLastVec = prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "kognition_runtime_approval_last_request_timestamp_seconds",
			Help: "Unix time of the last call to a runtime approval endpoint, by endpoint, channel and kind of credential.",
		}, []string{"endpoint", "channel", "credential"})
		ctrlmetrics.Registry.MustRegister(approvalRequestsVec, approvalLastVec)
	})
	return approvalRequestsVec
}

// target records the approval a call is about. Call it only with names the rules have validated.
func (t *approvalTrace) target(namespace, name string) { t.namespace, t.name = namespace, name }

// refuse writes a refusal made before the shared rules ran and notes why.
func (t *approvalTrace) refuse(response http.ResponseWriter, status int, message, reason string, cause error) {
	t.reason, t.cause = reason, cause
	http.Error(response, message, status)
}

// refuseWith writes the shared rules' refusal, and a 429 says how long to wait, which is what is left
// of the window that blocked the call (at least a second), not the whole window.
func (t *approvalTrace) refuseWith(response http.ResponseWriter, refusal *actionrules.Error) {
	t.refusal = refusal
	if refusal.Kind == actionrules.KindRateLimited {
		wait := refusal.RetryAfter
		if wait <= 0 || wait > attemptWindow {
			wait = attemptWindow
		}
		seconds := int((wait + time.Second - 1) / time.Second)
		response.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	http.Error(response, refusal.Message, refusal.HTTPStatus())
}

// approvalLogger writes the line for one endpoint.
type approvalLogger struct {
	logger            *zap.Logger
	endpoint, channel string
}

func newApprovalLogger(endpoint, channel string) approvalLogger {
	return approvalLogger{logger: zap.NewNop(), endpoint: endpoint, channel: channel}
}

// withLogger returns the logger set; a nil logger logs nowhere.
func (l approvalLogger) withLogger(logger *zap.Logger) approvalLogger {
	if logger == nil {
		logger = zap.NewNop()
	}
	l.logger = logger
	return l
}

// statusRecorder remembers the status a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// serve runs a handler and writes its line. A request with no id is given one, so the line can always
// be correlated with others of the same request.
func (l approvalLogger) serve(response http.ResponseWriter, request *http.Request, handle func(http.ResponseWriter, *http.Request, *approvalTrace)) {
	if requestid.FromContext(request.Context()) == "" {
		request = request.WithContext(requestid.NewContext(request.Context(), requestid.Generate()))
	}
	recorder := &statusRecorder{ResponseWriter: response, status: http.StatusOK}
	trace := &approvalTrace{}
	// A handler that panics is still a call: net/http recovers it and answers nothing that could be
	// counted, so the call is counted as a 500 and the panic goes on to the server.
	finished := false
	defer func() {
		if !finished {
			l.write(request, http.StatusInternalServerError, trace)
		}
	}()
	handle(recorder, request, trace)
	finished = true
	l.write(request, recorder.status, trace)
}

func (l approvalLogger) write(request *http.Request, status int, trace *approvalTrace) {
	credential := trace.credential
	if credential == "" {
		credential = credentialNone
	}
	approvalRequests().WithLabelValues(l.endpoint, l.channel, credential, strconv.Itoa(status)).Inc()
	approvalLastRequest().WithLabelValues(l.endpoint, l.channel, credential).SetToCurrentTime()
	fields := []zap.Field{
		zap.String("endpoint", l.endpoint), zap.String("channel", l.channel), zap.Int("status", status),
		zap.String("remoteAddr", request.RemoteAddr), requestid.ZapField(request.Context()),
	}
	if trace.name != "" {
		fields = append(fields, zap.String("namespace", trace.namespace), zap.String("approval", trace.name))
	}
	cause := trace.cause
	if refusal := trace.refusal; refusal != nil {
		fields = append(fields, zap.String("kind", string(refusal.Kind)))
		if cause == nil {
			cause = refusal.Cause
		}
	}
	if trace.reason != "" {
		fields = append(fields, zap.String("reason", trace.reason))
	}
	if cause != nil {
		fields = append(fields, zap.Error(cause))
	}
	const message = "runtime approval request"
	switch {
	case status >= http.StatusInternalServerError:
		l.logger.Error(message, fields...)
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests:
		// A credential, a policy or a limit said no: what an operator looks for first.
		l.logger.Warn(message, fields...)
	default:
		l.logger.Info(message, fields...)
	}
}
