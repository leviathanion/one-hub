import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { build } from 'esbuild';
import { createInstance } from 'i18next';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';

const require = createRequire(import.meta.url);
const { I18nextProvider } = require('react-i18next');
const { createTheme, ThemeProvider } = require('@mui/material/styles');
const theme = createTheme({ components: { MuiDialog: { defaultProps: { disablePortal: true } } } });
const root = fileURLToPath(new URL('../../../../', import.meta.url));
const compiled = await build({
  absWorkingDir: root,
  stdin: {
    contents: `export { default as Dialog } from './src/views/Channel/component/CodexUsageDialog.jsx';
      export { normalizeCodexUsageSnapshot } from './src/views/Channel/component/codexUsage.js';`,
    resolveDir: root
  },
  alias: { 'ui-component': './src/ui-component' },
  bundle: true,
  packages: 'external',
  format: 'cjs',
  platform: 'node',
  jsx: 'automatic',
  write: false,
  define: { 'import.meta.env': '{}' }
});
const module = { exports: {} };
new Function('module', 'exports', 'require', compiled.outputFiles[0].text)(module, module.exports, (id) =>
  id === 'utils/common' ? {} : require(id)
);
const { Dialog, normalizeCodexUsageSnapshot } = module.exports;

async function render(detail, locale = 'zh_CN') {
  const i18n = createInstance();
  const translation = require(`../../../i18n/locales/${locale}.json`);
  await i18n.init({ lng: locale, resources: { [locale]: { translation } } });
  const snapshot = normalizeCodexUsageSnapshot({ channel_id: 7, windows: [{ window_key: 'five_hour', used_percent: 25 }], ...detail });
  return renderToStaticMarkup(
    createElement(I18nextProvider, { i18n }, createElement(ThemeProvider, { theme }, createElement(Dialog, { open: true, snapshot })))
  )
    .replace(/<style[^>]*>[\s\S]*?<\/style>/g, '')
    .replace(/<[^>]+>/g, ' ')
    .replace(/\s+/g, ' ');
}

test('附加限额独立展示功能状态、自定义窗口、显式零和未知用量', async () => {
  const text = await render({
    allowed: false,
    rate_limit_reached_type: 'workspace_member_usage_limit_reached',
    additional_rate_limits: [
      {
        limit_name: 'Spark',
        metered_feature: 'codex_spark',
        allowed: true,
        windows: [
          { window_key: 'custom', label: 'Primary', used_percent: 0, window_seconds: 900 },
          { window_key: 'custom', label: 'Secondary', used: 3, limit: 4, window_seconds: 3600 }
        ]
      },
      { metered_feature: 'Review' }
    ]
  });
  assert.match(text, /受限原因: 工作区成员已达到用量上限/);
  assert.match(text, /5 小时窗口 25%.*其他限额 Spark 可用 计量功能: codex_spark 主窗口 0% 0% 900s.*次窗口 3\/4.*3600s.*Review 待确认/);
});

test('附加窗口缺少周期和用量时保留主次角色及待确认状态', async () => {
  const windows = ['Primary', 'Secondary'].map((label) => ({
    window_key: 'custom',
    label,
    window_seconds: 0,
    resets_at: 0,
    resets_in_seconds: 0
  }));
  const text = await render({ additional_rate_limits: [{ limit_name: 'Spark', windows }] });
  const feature = text.slice(text.indexOf('Spark'));
  assert.match(feature, /Spark 待确认 主窗口 --.*次窗口 --/);
  assert.doesNotMatch(feature, /每周窗口|5 小时窗口|0%|可用|已到期/);
});

test('缺失可选数据时不显示额外区块，未知原因按文本转义', async () => {
  assert.doesNotMatch(await render({}), /其他限额|受限原因/);
  assert.match(await render({ rate_limit_reached_type: '<future>' }), /受限原因: &lt;future&gt;/);
});

test('四种语言均翻译限额原因和功能标签', async () => {
  for (const locale of ['zh_CN', 'zh_HK', 'en_US', 'ja_JP']) {
    const text = await render(
      {
        rate_limit_reached_type: 'workspace_owner_credits_depleted',
        additional_rate_limits: [{ limit_name: 'Spark', metered_feature: 'api' }]
      },
      locale
    );
    assert.match(text, /Spark.*api/);
    assert.doesNotMatch(text, /channel_row\.|workspace_owner_credits_depleted/);
  }
});
