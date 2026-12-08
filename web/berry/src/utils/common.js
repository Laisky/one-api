import { markPrivateError } from '../../../legacy/browser-sentry-privacy.mjs';
import React from 'react';
import { enqueueSnackbar } from 'notistack';
import { snackbarConstants } from 'constants/SnackbarConstants';
import { API } from './api';

export function getSystemName() {
  let system_name = localStorage.getItem('system_name');
  if (!system_name) return 'One API';
  return system_name;
}

export function isMobile() {
  return window.innerWidth <= 600;
}

export function SnackbarHTMLContent({ htmlContent }) {
  return <div dangerouslySetInnerHTML={{ __html: htmlContent }} />;
}

export function getSnackbarOptions(variant) {
  let options = snackbarConstants.Common[variant];
  if (isMobile()) {
    // 合并 options 和 snackbarConstants.Mobile
    options = { ...options, ...snackbarConstants.Mobile };
  }
  return options;
}

// Interceptor and caller handling must not notify twice for the same failure.
const notifiedErrors = new WeakSet();

/** showError reports failures once without logging request credentials. */
export function showError(error) {
  if (error?.code === 'ERR_CANCELED' || error?.name === 'CanceledError') return;
  if (error && typeof error === 'object') {
    if (notifiedErrors.has(error)) return;
    notifiedErrors.add(error);
  }
  if (error?.message) {
    if (error.name === 'AxiosError') {
      switch (error.response?.status) {
        case 429:
          enqueueSnackbar('错误：请求次数过多，请稍后再试！', getSnackbarOptions('ERROR'));
          break;
        case 500:
          enqueueSnackbar('错误：服务器内部错误，请联系管理员！', getSnackbarOptions('ERROR'));
          break;
        case 405:
          enqueueSnackbar('本站仅作演示之用，无服务端！', getSnackbarOptions('INFO'));
          break;
        default:
          enqueueSnackbar('错误：' + error.message, getSnackbarOptions('ERROR'));
      }
      return;
    }
    enqueueSnackbar('错误：' + error.message, getSnackbarOptions('ERROR'));
  } else {
    enqueueSnackbar('错误：' + error, getSnackbarOptions('ERROR'));
  }
}

export function showNotice(message, isHTML = false) {
  if (isHTML) {
    enqueueSnackbar(<SnackbarHTMLContent htmlContent={message} />, getSnackbarOptions('NOTICE'));
  } else {
    enqueueSnackbar(message, getSnackbarOptions('NOTICE'));
  }
}

export function showWarning(message) {
  enqueueSnackbar(message, getSnackbarOptions('WARNING'));
}

export function showSuccess(message) {
  enqueueSnackbar(message, getSnackbarOptions('SUCCESS'));
}

export function showInfo(message) {
  enqueueSnackbar(message, getSnackbarOptions('INFO'));
}

export async function getOAuthState() {
  const res = await API.get('/api/oauth/state');
  const { success, message, data } = res.data;
  if (success) {
    return data;
  } else {
    showError(message);
    return '';
  }
}

export async function onGitHubOAuthClicked(github_client_id, openInNewTab = false) {
  const state = await getOAuthState();
  if (!state) return;
  let url = `https://github.com/login/oauth/authorize?client_id=${github_client_id}&state=${state}&scope=user:email`;
  if (openInNewTab) {
    window.open(url);
  } else {
    window.location.href = url;
  }
}

export async function onLarkOAuthClicked(lark_client_id) {
  const state = await getOAuthState();
  if (!state) return;
  let redirect_uri = `${window.location.origin}/oauth/lark`;
  window.open(
    `https://accounts.feishu.cn/open-apis/authen/v1/authorize?redirect_uri=${redirect_uri}&client_id=${lark_client_id}&state=${state}`
  );
}

export async function onOidcClicked(auth_url, client_id, openInNewTab = false) {
  const state = await getOAuthState();
  if (!state) return;
  const redirect_uri = `${window.location.origin}/oauth/oidc`;
  const response_type = 'code';
  const scope = 'openid profile email';
  const url = `${auth_url}?client_id=${client_id}&redirect_uri=${redirect_uri}&response_type=${response_type}&scope=${scope}&state=${state}`;
  if (openInNewTab) {
    window.open(url);
  } else {
    window.location.href = url;
  }
}

/** isAdmin reads saved user data and returns whether its role permits administration. */
export function isAdmin() {
  let user = localStorage.getItem('user');
  if (!user) return false;
  try {
    user = JSON.parse(user);
  } catch (error) {
    throw markPrivateError(error, 'Saved user data could not be parsed.');
  }
  return user.role >= 10;
}

/** isRoot reads saved user data and returns whether its role permits root access. */
export function isRoot() {
  let user = localStorage.getItem('user');
  if (!user) return false;
  try {
    user = JSON.parse(user);
  } catch (error) {
    throw markPrivateError(error, 'Saved user data could not be parsed.');
  }
  return user.role >= 100;
}

export function timestamp2string(timestamp) {
  let date = new Date(timestamp * 1000);
  let year = date.getFullYear().toString();
  let month = (date.getMonth() + 1).toString();
  let day = date.getDate().toString();
  let hour = date.getHours().toString();
  let minute = date.getMinutes().toString();
  let second = date.getSeconds().toString();
  if (month.length === 1) {
    month = '0' + month;
  }
  if (day.length === 1) {
    day = '0' + day;
  }
  if (hour.length === 1) {
    hour = '0' + hour;
  }
  if (minute.length === 1) {
    minute = '0' + minute;
  }
  if (second.length === 1) {
    second = '0' + second;
  }
  return year + '-' + month + '-' + day + ' ' + hour + ':' + minute + ':' + second;
}

export function calculateQuota(quota = 0, digits = 2) {
  let quotaPerUnit = localStorage.getItem('quota_per_unit');
  quotaPerUnit = parseFloat(quotaPerUnit || '500000');

  return (quota / quotaPerUnit).toFixed(digits);
}

export function renderQuota(quota, digits = 2) {
  let displayInCurrency = localStorage.getItem('display_in_currency');
  displayInCurrency = displayInCurrency === 'true';
  if (displayInCurrency) {
    return '$' + calculateQuota(quota, digits);
  }
  return renderNumber(quota);
}

export const verifyJSON = (str) => {
  try {
    JSON.parse(str);
  } catch (e) {
    return false;
  }
  return true;
};

export function renderNumber(num) {
  if (num >= 1000000000) {
    return (num / 1000000000).toFixed(1) + 'B';
  } else if (num >= 1000000) {
    return (num / 1000000).toFixed(1) + 'M';
  } else if (num >= 10000) {
    return (num / 1000).toFixed(1) + 'k';
  } else {
    return num;
  }
}

/**
 * Renders a number with tooltip showing exact value when abbreviated.
 * WARNING: Returns JSX element for abbreviated numbers, plain value otherwise.
 * Only use in React components, not for plain text contexts.
 * @param {number} num - The number to render
 * @returns {JSX.Element|string|number} JSX span with tooltip for large numbers, plain value otherwise
 */
export function renderNumberWithTooltip(num) {
  const abbreviated = renderNumber(num);
  const exact = num.toLocaleString();

  // If the number was abbreviated, return JSX with tooltip
  if (num >= 10000) {
    return (
      <span title={exact} style={{ cursor: 'help', textDecoration: 'underline dotted' }}>
        {abbreviated}
      </span>
    );
  }

  // If not abbreviated, just return the number
  return abbreviated;
}

export function renderNumberForChart(num) {
  const abbreviated = renderNumber(num);
  const exact = num.toLocaleString();

  // For charts, return the abbreviated version but include exact in a data attribute or similar
  if (num >= 10000) {
    return `${abbreviated} (${exact})`;
  }

  return abbreviated;
}

export function renderQuotaWithPrompt(quota, digits) {
  let displayInCurrency = localStorage.getItem('display_in_currency');
  displayInCurrency = displayInCurrency === 'true';
  if (displayInCurrency) {
    return `（等价金额：${renderQuota(quota, digits)}）`;
  }
  return '';
}

export function downloadTextAsFile(text, filename) {
  let blob = new Blob([text], { type: 'text/plain;charset=utf-8' });
  let url = URL.createObjectURL(blob);
  let a = document.createElement('a');
  a.href = url;
  a.download = filename;
  a.click();
}

export function removeTrailingSlash(url) {
  if (url.endsWith('/')) {
    return url.slice(0, -1);
  } else {
    return url;
  }
}

let channelModels = undefined;
let channelDefaultModels = undefined;
// channelDefaultModelsUnsupported is true once /api/models/defaults answered HTTP 404: an older
// one-api without the endpoint, so fill-related falls back to the full catalog.
let channelDefaultModelsUnsupported = false;
// channelDefaultModelsRequest is the in-flight /api/models/defaults request, so retries never overlap.
let channelDefaultModelsRequest = undefined;

// CHANNEL_DEFAULT_MODELS_UNAVAILABLE_MESSAGE explains why fill-related added nothing while the defaults are unavailable.
const CHANNEL_DEFAULT_MODELS_UNAVAILABLE_MESSAGE =
  'Default models could not be loaded, so no related models were filled. Loading them again; please retry in a moment.';

/**
 * loadChannelModels caches the full provider catalog from /api/models, which feeds model
 * suggestions, and the zero-config recommendations from /api/models/defaults, which fill
 * related models. Each result is cached as soon as its own request settles, so a slow or failed
 * defaults request never delays or drops the catalog. The returned promise settles with the
 * catalog request alone; a failed catalog request is rethrown for the caller to report.
 */
export async function loadChannelModels() {
  loadChannelDefaultModels();
  const catalog = await API.get('/api/models');
  const { success, data } = catalog.data;
  if (!success) {
    return;
  }
  channelModels = data;
  localStorage.setItem('channel_models', JSON.stringify(data));
}

/**
 * loadChannelDefaultModels requests /api/models/defaults and caches the outcome through
 * storeChannelDefaultModels. It returns the in-flight request when one is already running, and the
 * returned promise never rejects.
 */
export function loadChannelDefaultModels() {
  if (channelDefaultModelsRequest === undefined) {
    channelDefaultModelsRequest = API.get('/api/models/defaults')
      .then(
        (response) => storeChannelDefaultModels({ status: 'fulfilled', value: response }),
        (reason) => storeChannelDefaultModels({ status: 'rejected', reason })
      )
      .finally(() => {
        channelDefaultModelsRequest = undefined;
      });
  }
  return channelDefaultModelsRequest;
}

/**
 * retryChannelDefaultModels handles a fill-related click while the defaults are unavailable: it
 * reports that nothing was filled and requests the defaults again. It returns the request promise,
 * which never rejects.
 */
export function retryChannelDefaultModels() {
  showError(CHANNEL_DEFAULT_MODELS_UNAVAILABLE_MESSAGE);
  return loadChannelDefaultModels();
}

/**
 * storeChannelDefaultModels caches a successful /api/models/defaults result. An HTTP 404 marks the
 * endpoint unsupported (an older server), so getChannelDefaultModels falls back to the full catalog.
 * Any other failure leaves the defaults unavailable, so fill-related adds nothing until a retry
 * loads them. Both drop stale persisted defaults; the API interceptor has already reported a failed
 * request, so only a string summary is logged. It runs detached from its callers, so it never
 * throws: a storage failure is logged instead.
 */
function storeChannelDefaultModels(result) {
  try {
    const body = result.status === 'fulfilled' ? result.value?.data : undefined;
    if (body?.success && body.data && typeof body.data === 'object') {
      channelDefaultModels = body.data;
      channelDefaultModelsUnsupported = false;
      localStorage.setItem('channel_default_models', JSON.stringify(body.data));
      return;
    }
    const reason = result.status === 'rejected' ? String(result.reason?.message || result.reason) : 'unsuccessful response';
    channelDefaultModelsUnsupported = result.status === 'rejected' && result.reason?.response?.status === 404;
    if (channelDefaultModelsUnsupported) {
      console.warn('The server has no default channel models endpoint, so related models fall back to the full catalog: ' + reason);
    } else {
      console.warn('Default channel models are unavailable, so fill-related adds nothing until they load: ' + reason);
    }
    channelDefaultModels = undefined;
    localStorage.removeItem('channel_default_models');
  } catch (error) {
    console.warn('Default channel models could not be cached: ' + String(error?.message || error));
  }
}

/**
 * getChannelDefaultModels returns the zero-config recommended models for type: the cached or saved
 * defaults, or the full catalog's models when the server has no defaults endpoint. It returns null
 * while the defaults are unavailable (not loaded yet or a failed request), so callers never fill the
 * full catalog by mistake.
 */
export function getChannelDefaultModels(type) {
  if (channelDefaultModelsUnsupported) {
    return getChannelModels(type);
  }
  if (channelDefaultModels === undefined) {
    const saved = localStorage.getItem('channel_default_models');
    if (saved) {
      try {
        channelDefaultModels = JSON.parse(saved);
      } catch (error) {
        throw markPrivateError(error, 'Saved model data could not be parsed.');
      }
    }
  }
  if (channelDefaultModels && typeof channelDefaultModels === 'object') {
    const models = channelDefaultModels[type];
    return Array.isArray(models) ? models : [];
  }
  return null;
}

/** getChannelModels returns cached or saved models for type without changing storage parse errors. */
export function getChannelModels(type) {
  if (channelModels !== undefined && type in channelModels) {
    return channelModels[type];
  }
  let models = localStorage.getItem('channel_models');
  if (!models) {
    return [];
  }
  try {
    channelModels = JSON.parse(models);
  } catch (error) {
    throw markPrivateError(error, 'Saved model data could not be parsed.');
  }
  if (type in channelModels) {
    return channelModels[type];
  }
  return [];
}

export function copy(text, name = '') {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard
      .writeText(text)
      .then(
        () => {
          showNotice(`复制${name}成功！`, true);
        },
        () => {
          text = `复制${name}失败，请手动复制：<br /><br />${text}`;
          enqueueSnackbar(<SnackbarHTMLContent htmlContent={text} />, getSnackbarOptions('COPY'));
        }
      )
      .catch(reportUIError);
  } else {
    const textArea = document.createElement('textarea');
    textArea.value = text;
    document.body.appendChild(textArea);
    textArea.select();
    try {
      document.execCommand('copy');
      showNotice(`复制${name}成功！`, true);
    } catch (err) {
      text = `复制${name}失败，请手动复制：<br /><br />${text}`;
      enqueueSnackbar(<SnackbarHTMLContent htmlContent={text} />, getSnackbarOptions('COPY'));
    }
    document.body.removeChild(textArea);
  }
}

const reportUIError = showError;
