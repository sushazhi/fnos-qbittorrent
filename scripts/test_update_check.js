#!/usr/bin/env node
/** Regression tests for update-check.js version comparison. */
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const root = path.resolve(__dirname, '..');
const source = fs.readFileSync(path.join(root, 'app', 'ui', 'update-check.js'), 'utf8');
const match = source.match(/function compareVersions\(current, latest\) \{[\s\S]*?\n  \}/);
if (!match) throw new Error('compareVersions function not found');

const context = {};
vm.createContext(context);
vm.runInContext(match[0], context);

const cases = [
  ['5.3.1.1', '5.3.1.0', -1],
  ['5.3.1.0', '5.3.1.1', 1],
  ['5.3.1', '5.3.1.0', 0],
  ['5.3.1.0', '5.3.1', 0],
  ['v5.3.1.1', 'v5.3.1.0', -1],
  ['5.3.1.9', '5.3.1.10', 1],
  ['5.3.1.10', '5.3.1.9', -1],
];

for (const [current, latest, expected] of cases) {
  const actual = context.compareVersions(current, latest);
  if (actual !== expected) {
    throw new Error(`${current} -> ${latest}: expected ${expected}, got ${actual}`);
  }
}

console.log('update-check version comparison tests passed');
