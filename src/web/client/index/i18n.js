import en from './locales/en.js';
import ru from './locales/ru.js';
import zhHans from './locales/zh-Hans.js';
import zhHant from './locales/zh-Hant.js';

const messages = { en, ru, 'zh-Hans': zhHans, 'zh-Hant': zhHant };
const storageKey = 'cinemator-language';
let language;
try {
  language = localStorage.getItem(storageKey);
} catch {}
if (!Object.hasOwn(messages, language)) {
  language =
    (navigator.languages || [navigator.language])
      .map((tag) => {
        try {
          const locale = new Intl.Locale(tag);
          if (locale.language !== 'zh') return locale.language;
          return `zh-${locale.maximize().script}`;
        } catch {
          return undefined;
        }
      })
      .find((tag) => Object.hasOwn(messages, tag)) || 'en';
}

const numbers = new Map();
let plural;

export function number(value, options) {
  const key = options ? JSON.stringify(options) : '';
  if (!numbers.has(key)) numbers.set(key, new Intl.NumberFormat(language, options));
  return numbers.get(key).format(value);
}

export function t(key, params = {}) {
  let message = messages[language][key] ?? en[key] ?? key;
  if (typeof message === 'object') {
    plural ??= new Intl.PluralRules(language);
    message = message[plural.select(params.count)] ?? message.other;
  }
  return message.replace(/\{(\w+)\}/g, (_, name) =>
    typeof params[name] === 'number' ? number(params[name]) : String(params[name] ?? `{${name}}`),
  );
}

export function errorKey(error, fallback) {
  return Object.hasOwn(en, error?.message) ? error.message : fallback;
}

export function setText(element, key, params = {}) {
  if (!key) {
    delete element.dataset.i18n;
    delete element.dataset.i18nParams;
    if (element.textContent !== '') element.textContent = '';
    return;
  }
  const serialized = JSON.stringify(params);
  const text = t(key, params);
  if (element.dataset.i18n !== key) element.dataset.i18n = key;
  if (element.dataset.i18nParams !== serialized) element.dataset.i18nParams = serialized;
  if (element.textContent !== text) element.textContent = text;
}

function localize(root = document) {
  for (const element of root.querySelectorAll('[data-i18n]')) {
    element.textContent = t(element.dataset.i18n, JSON.parse(element.dataset.i18nParams || '{}'));
  }
  for (const attribute of ['title', 'aria-label', 'placeholder', 'alt']) {
    for (const element of root.querySelectorAll(`[data-i18n-${attribute}]`)) {
      element.setAttribute(attribute, t(element.getAttribute(`data-i18n-${attribute}`)));
    }
  }
  for (const template of root.querySelectorAll('template')) localize(template.content);
}

function applyLanguage() {
  try {
    localStorage.setItem(storageKey, language);
  } catch {}
  document.documentElement.lang = language;
  document.getElementById('languageSelect').value = language;
  localize();
}

document.getElementById('languageSelect').addEventListener('change', (event) => {
  if (!Object.hasOwn(messages, event.target.value)) return;
  if (language !== event.target.value) {
    numbers.clear();
    plural = undefined;
  }
  language = event.target.value;
  applyLanguage();
  document.dispatchEvent(new Event('cinemator:languagechange'));
});
applyLanguage();
