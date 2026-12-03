// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

/* Kognition Studio — advisory access: disables controls the caller's Kubernetes
 * identity cannot use, with an explanation. Advice only: the API server and
 * Kognition's admission checks decide every request, so a control that is left
 * enabled can still fail, and a forged request for a disabled one is still refused. */
"use strict";

const StudioAccess = (() => {
  const TTL_MS = 30000;
  const cache = new Map(); // namespace -> { at, advice|null, pending: Promise|null }
  let options = { enabled: () => false, onChange: () => {}, onBlocked: () => {} };

  function configure(next) {
    options = { ...options, ...next };
  }

  function entry(ns) {
    let item = cache.get(ns);
    if (!item) {
      item = { at: 0, advice: null, pending: null };
      cache.set(ns, item);
    }
    return item;
  }

  // Never throws and never denies on failure: no advice means nothing is disabled.
  async function fetchAdvice(ns) {
    try {
      const response = await fetch(`/api/access?namespace=${encodeURIComponent(ns)}`, { headers: { Accept: "application/json" } });
      if (!response.ok) return null;
      const body = await response.json();
      return body && body.available === true && body.kinds ? body : null;
    } catch (_) {
      return null;
    }
  }

  function load(ns) {
    const item = entry(ns);
    const fresh = item.at && Date.now() - item.at < TTL_MS;
    if (fresh || item.pending) return item.pending || Promise.resolve(item.advice);
    item.pending = fetchAdvice(ns).then((advice) => {
      item.advice = advice;
      item.at = Date.now();
      item.pending = null;
      options.onChange();
      return advice;
    });
    return item.pending;
  }

  // Forget what was learned, for example after the server refused a request the
  // advice allowed or after the user's role changed.
  function invalidate() {
    cache.clear();
    options.onChange();
  }

  function verdict(advice, kind, verb) {
    const value = advice && advice.kinds && advice.kinds[kind] && advice.kinds[kind][verb];
    return value === "allowed" || value === "denied" ? value : "unknown";
  }

  const VERB_TEXT = { create: "create", update: "update", delete: "delete" };

  function explain(label, kind, verb, namespace, namespaced) {
    const where = namespaced ? `in namespace ${namespace}` : "(cluster-scoped)";
    return `${label} is unavailable: your Kubernetes identity may not ${VERB_TEXT[verb] || verb} ${kind} resources ${where}. ` +
      "This comes from the cluster's own access review and is advice only; the server still decides every request. " +
      "Ask a cluster administrator for a Kognition role that allows it.";
  }

  // controls: [{ button, label, kind, verb, namespace, namespaced }]. A control that
  // is already disabled for another reason is left alone and not explained here.
  function apply(controls, noteElement) {
    const sentences = [];
    for (const control of controls) {
      const { button } = control;
      if (!button) continue;
      const ns = control.namespaced ? control.namespace : (control.namespace || "default");
      const advice = options.enabled() && control.kind ? entry(ns).advice : null;
      const denied = !button.disabled && control.kind && verdict(advice, control.kind, control.verb) === "denied";
      if (denied) {
        const text = explain(control.label, control.kind, control.verb, control.namespace, control.namespaced);
        button.setAttribute("aria-disabled", "true");
        button.setAttribute("aria-describedby", noteElement.id);
        button.dataset.access = "denied";
        button.title = text;
        button.dataset.accessMessage = text;
        sentences.push(text);
      } else {
        if (button.dataset.access === "denied") {
          button.removeAttribute("aria-disabled");
          button.removeAttribute("aria-describedby");
          button.removeAttribute("title");
          delete button.dataset.access;
          delete button.dataset.accessMessage;
        }
      }
      if (options.enabled() && control.kind && !button.disabled) load(ns);
    }
    noteElement.textContent = sentences.join(" ");
    noteElement.hidden = sentences.length === 0;
  }

  // A denied control keeps keyboard focus and stays announced as unavailable, but
  // does nothing: the capture-phase listener stops the click before the control's own.
  function guard(container) {
    container.addEventListener("click", (event) => {
      const button = event.target.closest && event.target.closest("button[data-access='denied']");
      if (!button) return;
      event.preventDefault();
      event.stopImmediatePropagation();
      options.onBlocked(button.dataset.accessMessage || "");
    }, true);
  }

  return { configure, load, invalidate, apply, guard, verdict, explain };
})();
