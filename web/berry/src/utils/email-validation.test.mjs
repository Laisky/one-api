import assert from 'node:assert/strict';
import { test } from 'node:test';
import { emailField } from './email-validation.js';

const schema = emailField('Invalid email').required('Email required');

for (const address of [
  'first-last@example.test',
  'a+b@example.test',
  'alice@bücher.example',
  'françois@example.test',
  '"first last"@example.test'
]) {
  test('accepts and preserves ' + address, () => {
    assert.equal(schema.validateSync(address), address);
  });
}

for (const address of ['alice@example', 'a..b@example.test', 'a@example.test\n']) {
  test('rejects ' + JSON.stringify(address), () => {
    assert.throws(() => schema.validateSync(address), /Invalid email/);
  });
}

test('required email keeps its own error message', () => {
  assert.throws(() => schema.validateSync(''), /Email required/);
});
