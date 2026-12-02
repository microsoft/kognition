// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package admission

// AgentServiceExecutionAnnotation marks an AgentJob or AgentInstance that the
// controller routes to a published AgentService, for example for a Solution that
// targets a service. The dispatcher builds the destination workload from it, so it
// belongs to the controller alone: a person who could set it could aim a run they
// are allowed to start at another Agent's workload.
const AgentServiceExecutionAnnotation = "kognition.dev/agent-service"

// routingAnnotationChanged reports whether a request sets, changes or removes the
// routing annotation. Creation compares against no annotation at all.
func routingAnnotationChanged(previous, current map[string]string) bool {
	return previous[AgentServiceExecutionAnnotation] != current[AgentServiceExecutionAnnotation]
}
