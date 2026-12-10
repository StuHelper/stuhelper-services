import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parse } from 'yaml';

const root = fileURLToPath(new URL('..', import.meta.url));
const modules = [
  ['moderation', 'moderation'],
  ['notifications', 'notifications'],
  ['favorites', 'favorites'],
  ['informationquery', 'information-query'],
  ['search', 'search'],
];
const sqlPatterns = {
  shared: /\b(?:SELECT|INSERT INTO|UPDATE [a-z]|DELETE FROM|CREATE TABLE)\b/,
  'information-query': /\b(?:SELECT|INSERT\s+INTO|UPDATE\s+[a-z_]|DELETE\s+FROM|CREATE\s+TABLE)\b/i,
  search: /\b(?:SELECT\s+.+\s+FROM|INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM|CREATE\s+TABLE)\b/i,
};

function checkSQLBoundary(directory, id) {
  const sqlPattern = sqlPatterns[id] ?? sqlPatterns.shared;
  const modulePath = 'github.com/StuHelper/stuhelper-services';
  const ownPrefix = `${modulePath}/${directory}`;
  const files = fs.readdirSync(path.join(root, directory), { recursive: true });
  for (const file of files) {
    if (!file.endsWith('.go') || file.endsWith('_test.go') || /^(?:node_modules|\.tools|bin)\//.test(file)) continue;
    const source = fs.readFileSync(path.join(root, directory, file), 'utf8');
    for (const [, imported] of source.matchAll(/"(github\.com\/StuHelper\/stuhelper-[^"\s]+)"/g)) {
      const allowed = imported === 'github.com/StuHelper/stuhelper-platform'
        || imported.startsWith('github.com/StuHelper/stuhelper-platform/')
        || imported === ownPrefix
        || imported.startsWith(`${ownPrefix}/`);
      assert(allowed, `Cross-module implementation import (${id}): ${directory}/${file} -> ${imported}`);
    }
    if (file.startsWith('postgres/')) continue;
    assert(!sqlPattern.test(source), `SQL outside repository: ${directory}/${file}`);
    if (id === 'search') {
      const code = source
        .replace(/\/\*[\s\S]*?\*\//g, ' ')
        .replace(/\/\/[^\n]*/g, ' ')
        .replace(/`[^`]*`/g, '""')
        .replace(/"(?:\\.|[^"\\])*"/g, '""');
      assert(!/\b(?:sql\.DB|sql\.Tx|pgx)\b/.test(code), `Database handle outside repository: ${directory}/${file}`);
    }
  }
}

function checkManifest(directory, id) {
  const read = file => fs.readFileSync(path.join(root, directory, file), 'utf8');
  const manifest = parse(read('module.yaml'));
  assert.equal(manifest.id, id, `${directory}/module.yaml: unexpected module ID`);
  assert.equal(manifest.kind, 'module', `${id}: unexpected kind`);
  assert(Number.isInteger(manifest.api) && manifest.api > 0, `${id}: invalid API version`);
  for (const spec of manifest.specifications ?? []) read(spec);

  const scenarios = manifest.scenario_tests;
  assert(scenarios && typeof scenarios === 'object' && !Array.isArray(scenarios), `${id}: expected a scenario_tests mapping`);
  const entries = Object.entries(scenarios);
  assert(entries.length > 0, `${id}: no registered scenarios`);
  for (const [scenario, references] of entries) {
    assert(Array.isArray(references) && references.length > 0, `${id}/${scenario}: no test references`);
    for (const reference of references) {
      const match = /^([\w.-]+(?:\/[\w.-]+)*_test\.go)#(Test\w+)$/.exec(reference);
      assert(match && !match[1].split('/').includes('..'), `${id}/${scenario}: invalid test reference ${reference}`);
      const [, file, name] = match;
      assert(new RegExp(`^func\\s+${name}\\s*\\(`, 'm').test(read(file)), `${id}/${scenario}: missing test ${reference}`);
    }
  }
  console.log(`PASS: ${id} manifest, ${entries.length} scenarios and SQL boundary`);
}

function checkSearchImports() {
  const packages = execFileSync('go', ['list', '-json', './...'], {
    cwd: path.join(root, 'search'),
    env: { ...process.env, GOWORK: 'off' },
    encoding: 'utf8',
  }).trim().split(/\n(?=\{)/).map(chunk => JSON.parse(chunk));
  for (const pkg of packages) {
    if (pkg.ImportPath === 'github.com/StuHelper/stuhelper-services/search/postgres'
      || pkg.ImportPath.startsWith('github.com/StuHelper/stuhelper-services/search/postgres/')) continue;
    for (const imp of pkg.Imports ?? []) {
      assert(imp !== 'database/sql' && !imp.startsWith('github.com/jackc/pgx'),
        `Forbidden database import ${imp} in ${pkg.ImportPath}`);
    }
  }
}

function readPinnedSearchSchema(name) {
  const schemaPath = path.join(root, 'search', 'contracts', name);
  const bytes = fs.readFileSync(schemaPath);
  const checksum = createHash('sha256').update(bytes).digest('hex');
  assert.equal(fs.readFileSync(`${schemaPath}.sha256`, 'utf8'), `${checksum}  ${name}\n`);
  return JSON.parse(bytes);
}

for (const [directory, id] of modules) {
  checkSQLBoundary(directory, id);
  checkManifest(directory, id);
}

checkSearchImports();
const event = readPinnedSearchSchema('discovery-event.schema.json');
assert.equal(event.properties.specversion.const, '1.0');
assert.deepEqual(event.properties.source.enum, ['catalog', 'reviews', 'resources']);
assert.deepEqual(event.properties.type.enum, ['catalog.discovery.v1', 'reviews.discovery.v1', 'resources.discovery.v1']);
assert.deepEqual(event.properties.data.properties.target.properties.kind.enum, ['school', 'course', 'teacher', 'review', 'resource']);

const activity = readPinnedSearchSchema('discovery-activity.schema.json');
assert.equal(activity['x-schema-version'], '2.0.0');
assert(activity.oneOf.every(schema => schema.properties.type.const === 'discovery.activity.v2'));
assert.deepEqual(
  activity.oneOf.map(schema => [schema.properties.source.const, Object.keys(schema.properties.data.properties.metrics.properties)]),
  [['catalog', ['views']], ['reviews', ['reviews', 'interactions']], ['favorites', ['favorites']]],
);
console.log('PASS: search import boundary and discovery event schemas and SHA-256');
