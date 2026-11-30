// Repair the pinned OpenAPI renderer's repeated response-header anchors in output.
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parse, serialize } from 'parse5';
import { walk } from './site.mjs';

// The pinned starlight-openapi renderer emits the same "headers" ID for every
// response. Keep the first deep link and disambiguate subsequent headings and
// their own permalink. This narrow output fix runs before Pagefind indexing.
export function repairHeaderAnchors(input) {
  const tree = parse(input);
  const used = new Set();
  const headings = [];
  const attr = (node, name) => node?.attrs?.find(item => item.name === name);
  const hasClass = (node, name) => attr(node, 'class')?.value.split(/\s+/).includes(name);
  function visit(node) {
    const id = attr(node, 'id');
    if (id) used.add(id.value);
    if (id?.value === 'headers' && /^h[1-6]$/.test(node.tagName) && hasClass(node, 'sl-openapi-heading')) {
      const parent = node.parentNode;
      const section = hasClass(parent, 'sl-heading-wrapper') ? parent.parentNode : parent;
      if (hasClass(section, 'sl-openapi-section') && hasClass(section.parentNode, 'sl-openapi-section-post-panel')) headings.push(node);
    }
    node.childNodes?.forEach(visit);
  }
  visit(tree);
  if (headings.length < 2) return input;
  let suffix = 2;
  for (const heading of headings.slice(1)) {
    while (used.has('headers-' + suffix)) suffix++;
    const id = 'headers-' + suffix++;
    attr(heading, 'id').value = id;
    const wrapper = heading.parentNode;
    if (hasClass(wrapper, 'sl-heading-wrapper')) {
      const siblings = wrapper.childNodes.filter(child => child.tagName);
      const link = siblings[siblings.indexOf(heading) + 1];
      const href = attr(link, 'href');
      if (link?.tagName === 'a' && hasClass(link, 'sl-anchor-link') && href?.value === '#headers') href.value = '#' + id;
    }
  }
  return serialize(tree);
}

// openAPIAnchors installs the repair at Astro's generated-output hook so search
// indexes the corrected HTML. Only generated API pages are eligible for rewriting.
export function openAPIAnchors() {
  return {name:'catalog-openapi-response-anchors',hooks:{'astro:build:generated':({dir})=>{
    const api = path.join(fileURLToPath(dir),'api');
    for (const file of walk(api).filter(f=>f.endsWith('.html'))) {
      const original = fs.readFileSync(file,'utf8');
      const fixed = repairHeaderAnchors(original);
      if (fixed !== original) fs.writeFileSync(file,fixed);
    }
  }}};
}
