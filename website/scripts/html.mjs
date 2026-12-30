// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

// Queries rendered HTML and SVG. parse5 reads HTML as a browser does, and htmlparser2 reads XML.
import { compile } from 'css-select';
import { hasChildren, isTag } from 'domhandler';
import { textContent } from 'domutils';
import { parseDocument } from 'htmlparser2';
import { parse } from 'parse5';
import { adapter } from 'parse5-htmlparser2-tree-adapter';

// Every element in document order, including <template> content, which css-select's own search skips.
function allElements(document) {
  const elements = [];
  const pending = [document];
  while (pending.length) {
    const node = pending.pop();
    if (isTag(node)) elements.push(node);
    if (hasChildren(node)) {
      for (let index = node.children.length - 1; index >= 0; index--) pending.push(node.children[index]);
    }
  }
  return elements;
}

export function load(markup, { xmlMode = false, scriptingEnabled = true } = {}) {
  const document = xmlMode
    ? parseDocument(markup, { xmlMode })
    : parse(markup, { treeAdapter: adapter, scriptingEnabled });
  let elements;
  return (target) => {
    const nodes = typeof target === 'string'
      ? (elements ??= allElements(document)).filter(compile(target, { xmlMode }))
      : [target];
    return {
      length: nodes.length,
      toArray: () => nodes,
      attr: (name) => (nodes[0] && Object.hasOwn(nodes[0].attribs, name) ? nodes[0].attribs[name] : undefined),
      text: () => textContent(nodes),
    };
  };
}
