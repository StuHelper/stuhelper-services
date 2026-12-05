import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { synthesizeContract } from './notifications-title-catalog.mjs';

const root = fileURLToPath(new URL('..', import.meta.url));
const modules = [
  ['moderation', 'moderation'],
  ['notifications', 'notifications'],
  ['favorites', 'favorites'],
  ['informationquery', 'information-query'],
  ['search', 'search'],
];
const check = process.argv.includes('--check');
const temporary = check ? fs.mkdtempSync(path.join(os.tmpdir(), 'stuhelper-services-generate-')) : undefined;

try {
  for (const [directory, name] of modules) {
    const cwd = path.join(root, directory);
    const contract = `contracts/${name}.openapi.json`;
    const options = { cwd, stdio: 'inherit' };

    if (name === 'notifications') {
      const file = path.join(cwd, contract);
      const current = fs.readFileSync(file, 'utf8');
      const synthesized = synthesizeContract(current);
      if (check) {
        assert(current === synthesized, `${directory}/${contract} is out of sync with x-title-catalog: run make generate`);
      } else if (current !== synthesized) {
        fs.writeFileSync(file, synthesized);
      }
    }

    const goFile = `sdk/${name}.gen.go`;
    const tsFile = `sdk/${name}.gen.ts`;
    const goOutput = check ? path.join(temporary, path.basename(goFile)) : goFile;
    const tsOutput = check ? path.join(temporary, path.basename(tsFile)) : path.join(cwd, tsFile);
    if (!check) fs.mkdirSync(path.join(cwd, 'sdk'), { recursive: true });

    execFileSync('go', ['tool', 'oapi-codegen', '-generate', 'types,client', '-package', 'sdk', '-o', goOutput, contract], {
      ...options,
      env: { ...process.env, GOWORK: 'off' },
    });
    execFileSync('pnpm', ['exec', 'openapi-typescript', path.join(cwd, contract), '-o', tsOutput], { cwd: root, stdio: 'inherit' });

    if (check) {
      for (const [expected, actual] of [[goFile, goOutput], [tsFile, tsOutput]]) {
        assert(
          fs.readFileSync(path.join(cwd, expected)).equals(fs.readFileSync(actual)),
          `Generated SDK differs: ${directory}/${expected}. Run make generate.`,
        );
      }
    }
  }
} finally {
  if (temporary) fs.rmSync(temporary, { recursive: true, force: true });
}
