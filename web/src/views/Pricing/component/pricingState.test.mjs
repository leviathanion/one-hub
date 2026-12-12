import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import {
  addExtraRatio,
  getAddedExtraRatioConfigs,
  getAvailableExtraRatioConfigs,
  getExtraRatioLabel,
  numericExtraRatios,
  removeExtraRatio,
  updateExtraRatio
} from './extraRatiosState.mjs';
import { stablePricingJson } from './pricingComparison.mjs';
import { RATE_EXTRA_KEYS, rateRulesPayload, validateRateRules } from './rateRulesState.mjs';

const configSource = await readFile(new URL('./config.js', import.meta.url), 'utf8');
const { extraRatiosConfig } = await import(`data:text/javascript;charset=utf-8,${encodeURIComponent(configSource)}`);

test('价格策略分组键不受对象键顺序影响', () => {
  assert.equal(stablePricingJson({ b: 2, a: { y: 2, x: 1 } }), stablePricingJson({ a: { x: 1, y: 2 }, b: 2 }));
});

test('OpenAI TTL 分项同时支持输入价、条件倍率及可读标签', async () => {
  const ratios = { ttl_30m_tokens: '0', ttl_12h_tokens: '2.75' };
  assert.equal(numericExtraRatios(undefined), undefined);
  assert.deepEqual(numericExtraRatios({}), {});
  assert.deepEqual(numericExtraRatios(ratios), { ttl_30m_tokens: 0, ttl_12h_tokens: 2.75 });
  for (const key of Object.keys(ratios)) {
    assert.equal(extraRatiosConfig.find((item) => item.key === key)?.isPrompt, true);
    assert.ok(RATE_EXTRA_KEYS.includes(key));
    for (const locale of ['zh_CN', 'zh_HK', 'ja_JP', 'en_US']) {
      const content = await readFile(new URL(`../../../i18n/locales/${locale}.json`, import.meta.url), 'utf8');
      const { modelpricePage, pricing_edit, logPage } = JSON.parse(content);
      assert.match(modelpricePage[key], /cache_write_tokens/);
      assert.ok(pricing_edit.rateRules.meters[key]);
      assert.ok(logPage.quotaDetail.tokenKinds[key]);
    }
  }
});

test('清空 TTL 倍率保留可编辑草稿，基础价与条件规则都省略空分项并保留显式零', () => {
  const draft = updateExtraRatio({ cache_write_tokens: '1.25', ttl_30m_tokens: 3, ttl_12h_tokens: '0' }, 'ttl_30m_tokens', '');
  const expected = { cache_write_tokens: 1.25, ttl_12h_tokens: 0 };
  assert.deepEqual(numericExtraRatios(draft), expected);
  assert.deepEqual(numericExtraRatios({ ttl_30m_tokens: '' }), {});
  const rules = {
    version: 2,
    service_tier: [{ id: 'flex', when: { service_tier: ['flex'] }, multipliers: { input: 2, extra_multipliers: draft } }]
  };
  assert.deepEqual(validateRateRules(rules), {});
  for (const explicit of [true, false]) {
    assert.deepEqual(rateRulesPayload(rules, explicit).service_tier[0].multipliers.extra_multipliers, expected);
  }
  assert.equal(draft.ttl_30m_tokens, '');
  assert.deepEqual(numericExtraRatios(updateExtraRatio(draft, 'ttl_30m_tokens', '2.5')), { ...expected, ttl_30m_tokens: 2.5 });
});

test('条件倍率仍拒绝未知分项、负数和非法数值', () => {
  for (const extra of [{ unknown: '' }, { ttl_30m_tokens: -1 }, { ttl_12h_tokens: null }, { ttl_30m_tokens: 'invalid' }]) {
    const rules = { version: 2, schedule: { rules: [{ id: 'night', when: {}, multipliers: { extra_multipliers: extra } }] } };
    assert.throws(() => rateRulesPayload(rules, true), /invalid values/);
  }
});

test('cache_write_tokens 与 cache_creation_input_tokens 是两个独立的扩展倍率配置', () => {
  const keys = extraRatiosConfig.map(({ key }) => key);

  assert.ok(keys.includes('cache_write_tokens'));
  assert.ok(keys.includes('cache_creation_input_tokens'));
  assert.equal(new Set(keys).size, keys.length);
  assert.equal(
    extraRatiosConfig.some(({ name }) => name !== undefined),
    false
  );
});

test('cache_write_tokens 可新增、查看、编辑和删除', () => {
  const original = {};
  const added = addExtraRatio(original, 'cache_write_tokens');
  assert.deepEqual(added, { cache_write_tokens: 1 });
  assert.equal(
    getAddedExtraRatioConfigs(extraRatiosConfig, added).some(({ key }) => key === 'cache_write_tokens'),
    true
  );
  assert.equal(
    getAvailableExtraRatioConfigs(extraRatiosConfig, added).some(({ key }) => key === 'cache_write_tokens'),
    false
  );

  const updated = updateExtraRatio(added, 'cache_write_tokens', '1.25');
  assert.deepEqual(updated, { cache_write_tokens: '1.25' });

  const removed = removeExtraRatio(updated, 'cache_write_tokens');
  assert.deepEqual(removed, {});
  assert.deepEqual(original, {});
});

test('input_audio_transcription 可新增、查看、编辑和删除，并保留未知扩展倍率', () => {
  const original = { future_usage: 9 };
  const added = addExtraRatio(original, 'input_audio_transcription');
  assert.deepEqual(added, { future_usage: 9, input_audio_transcription: 1 });
  assert.equal(
    getAddedExtraRatioConfigs(extraRatiosConfig, added).some(({ key }) => key === 'input_audio_transcription'),
    true
  );
  assert.equal(
    getAvailableExtraRatioConfigs(extraRatiosConfig, added).some(({ key }) => key === 'input_audio_transcription'),
    false
  );

  const updated = updateExtraRatio(added, 'input_audio_transcription', '4');
  assert.deepEqual(updated, { future_usage: 9, input_audio_transcription: '4' });
  const removed = removeExtraRatio(updated, 'input_audio_transcription');
  assert.deepEqual(removed, { future_usage: 9 });
  assert.deepEqual(original, { future_usage: 9 });
});

test('扩展倍率在编辑器和价格列表共用本地化名称规则', () => {
  const translations = {
    'modelpricePage.input_audio_transcription': '输入音频转写倍率'
  };
  const t = (key, options) => translations[key] || options.defaultValue;

  assert.equal(getExtraRatioLabel(t, 'input_audio_transcription'), '输入音频转写倍率');
  assert.equal(getExtraRatioLabel(t, 'future_usage'), 'future_usage');
});
