/**
 * Ledger в Google Таблицах.
 *
 * Пользователь вносит траты и бюджеты прямо в листы, скрипт отправляет их
 * в публичный HTTP API Gateway, а отчёт и выгрузку CSV возвращает в листы.
 *
 * Листы:
 *   «Траты»    — Дата | Категория | Описание | Сумма | Статус
 *   «Бюджеты»  — Категория | Лимит | Статус
 *   «Отчёт»    — B1 и B2: период отчёта, ниже таблица по категориям
 *   «Выгрузка» — все траты из GET /api/transactions/export.csv
 *
 * Статус строки пишет только скрипт:
 *   «✓ …» — сохранено в Ledger;
 *   «✗ …» — точно не сохранено: исправьте строку, и она уйдёт снова;
 *   «? …» — ответа нет, трата могла сохраниться: проверьте «Выгрузку»
 *           и очистите статус, чтобы отправить строку ещё раз;
 *   «⚠ …» — отправленную трату изменили в таблице: в Ledger прежние данные.
 */

const TRANSACTIONS_SHEET = 'Траты';
const BUDGETS_SHEET = 'Бюджеты';
const REPORT_SHEET = 'Отчёт';
const EXPORT_SHEET = 'Выгрузка';

const TRANSACTION_HEADER = ['Дата', 'Категория', 'Описание', 'Сумма', 'Статус'];
const TX = { date: 0, category: 1, description: 2, amount: 3, status: 4 };
const BUDGET_HEADER = ['Категория', 'Лимит', 'Статус'];
const BUDGET = { category: 0, limit: 1, status: 2 };
const REPORT_HEADER = ['Категория', 'Сумма', 'Лимит', '% бюджета'];
const REPORT_FIRST_ROW = 4;

const SAVED = '✓';
const REJECTED = '✗';
const UNKNOWN = '?';
const CHANGED = '⚠';

// Requests sent at once by UrlFetchApp.fetchAll.
const REQUEST_BATCH = 20;
const AUTO_SEND_HANDLER = 'onLedgerEdit';

// --- Menu -----------------------------------------------------------------

function onOpen() {
  SpreadsheetApp.getUi()
    .createMenu('Ledger')
    .addItem('Подключиться…', 'showConnectDialog')
    .addItem('Подготовить листы', 'prepareSheets')
    .addSeparator()
    .addItem('Отправить новые траты', 'sendNewTransactions')
    .addItem('Отправить бюджеты', 'sendBudgets')
    .addItem('Обновить отчёт', 'refreshReport')
    .addItem('Выгрузить все траты (CSV)', 'exportTransactions')
    .addSeparator()
    .addItem('Включить автоотправку', 'enableAutoSend')
    .addItem('Выключить автоотправку', 'disableAutoSend')
    .addToUi();
}

function prepareSheets() {
  runFromMenu_(() => {
    const spreadsheet = SpreadsheetApp.getActive();
    transactionsSheet_(spreadsheet);
    budgetsSheet_(spreadsheet);
    reportSheet_(spreadsheet);
    notify_('Листы «Траты», «Бюджеты» и «Отчёт» готовы');
  });
}

function sendNewTransactions() {
  runFromMenu_(() => {
    const sheet = transactionsSheet_(SpreadsheetApp.getActive());
    const result = withDocumentLock_(() => sendTransactionRows_(sheet, null));
    notify_(summaryText_('Траты', result));
  });
}

function sendBudgets() {
  runFromMenu_(() => {
    const sheet = budgetsSheet_(SpreadsheetApp.getActive());
    const result = withDocumentLock_(() => sendBudgetRows_(sheet, null));
    notify_(summaryText_('Бюджеты', result));
  });
}

function refreshReport() {
  runFromMenu_(() => {
    const spreadsheet = SpreadsheetApp.getActive();
    const session = session_();
    const sheet = reportSheet_(spreadsheet);
    const timeZone = spreadsheet.getSpreadsheetTimeZone();
    const month = currentMonth_(timeZone);
    const from = dateText_(sheet.getRange(1, 2).getValue(), timeZone) || month.from;
    const to = dateText_(sheet.getRange(2, 2).getValue(), timeZone) || month.to;
    sheet.getRange(1, 2, 2, 1).setValues([[from], [to]]);
    const path = '/api/reports/summary?from=' + encodeURIComponent(from) + '&to=' + encodeURIComponent(to);
    const response = request_(session, 'get', path, null);
    if (response.code !== 200) {
      throw new Error('Отчёт не получен: ' + describeFailure_(response, false));
    }
    writeReport_(sheet, response.body, timeZone);
    notify_('Отчёт за ' + from + ' — ' + to + ' обновлён');
  });
}

function exportTransactions() {
  runFromMenu_(() => {
    const spreadsheet = SpreadsheetApp.getActive();
    const response = request_(session_(), 'get', '/api/transactions/export.csv', null);
    if (response.code !== 200) {
      throw new Error('Выгрузка не получена: ' + describeFailure_(response, false));
    }
    const rows = Utilities.parseCsv(response.text)
      .filter((row) => row.some((value) => value !== ''))
      .map(exportRow_);
    const sheet = sheet_(spreadsheet, EXPORT_SHEET);
    sheet.clearContents();
    if (rows.length > 0) {
      sheet.getRange(1, 1, rows.length, rows[0].length).setValues(rows);
      sheet.getRange(1, 1, 1, rows[0].length).setFontWeight('bold');
      sheet.setFrozenRows(1);
    }
    if (rows.length > 1) {
      sheet.getRange(2, 2, rows.length - 1, 1).setNumberFormat('yyyy-mm-dd');
    }
    notify_('Выгружено трат: ' + Math.max(rows.length - 1, 0));
  });
}

function enableAutoSend() {
  runFromMenu_(() => {
    deleteAutoSendTriggers_();
    ScriptApp.newTrigger(AUTO_SEND_HANDLER).forSpreadsheet(SpreadsheetApp.getActive()).onEdit().create();
    notify_('Автоотправка включена: трата уходит в Ledger, когда заполнены дата, категория и сумма; ' +
      'бюджет — когда заполнены категория и лимит');
  });
}

function disableAutoSend() {
  runFromMenu_(() => {
    const removed = deleteAutoSendTriggers_();
    notify_(removed > 0 ? 'Автоотправка выключена' : 'Автоотправка не была включена');
  });
}

// --- Connection -----------------------------------------------------------

function showConnectDialog() {
  const settings = PropertiesService.getUserProperties().getProperties();
  const html = HtmlService.createHtmlOutput(connectDialogHtml_(settings.ledgerUrl || '', settings.ledgerUser || ''))
    .setWidth(380)
    .setHeight(320);
  SpreadsheetApp.getUi().showModalDialog(html, 'Подключение к Ledger');
}

/**
 * Called by the connection dialog. Registers the user when asked, logs in and
 * keeps the address and the token in this user's properties; the password is
 * not stored.
 */
function connectLedger(form) {
  const url = baseUrl_(form && form.url);
  const username = String((form && form.username) || '').trim();
  const password = String((form && form.password) || '');
  if (username === '' || password === '') {
    throw new Error('Введите логин и пароль');
  }
  const credentials = { username: username, password: password };
  if (form.register) {
    const created = fetchJson_(url, 'post', '/api/auth/register', credentials, null);
    if (created.code !== 201) {
      throw new Error('Регистрация не удалась: ' + describeAuthFailure_(created));
    }
  }
  const login = fetchJson_(url, 'post', '/api/auth/login', credentials, null);
  if (login.code !== 200 || !login.body || !login.body.access_token) {
    throw new Error('Вход не удался: ' + describeAuthFailure_(login));
  }
  const expiresIn = Number(login.body.expires_in) || 0;
  PropertiesService.getUserProperties().setProperties({
    ledgerUrl: url,
    ledgerUser: username,
    ledgerToken: login.body.access_token,
    ledgerTokenExpires: String(Date.now() + expiresIn * 1000),
  });
  return 'Подключено: ' + username + ' → ' + url;
}

// --- Automatic sending ----------------------------------------------------

/**
 * Installable edit trigger (menu «Включить автоотправку»). Edits made by the
 * script itself do not fire it, so writing a status does not resend a row.
 */
function onLedgerEdit(e) {
  if (!e || !e.range) {
    return;
  }
  const sheet = e.range.getSheet();
  const name = sheet.getName();
  if (name !== TRANSACTIONS_SHEET && name !== BUDGETS_SHEET) {
    return;
  }
  const first = Math.max(e.range.getRow(), 2);
  const last = e.range.getLastRow();
  const statusColumn = (name === TRANSACTIONS_SHEET ? TX.status : BUDGET.status) + 1;
  if (last < first || e.range.getColumn() > statusColumn) {
    return; // the header or columns to the right of the table
  }
  const statusOnly = e.range.getColumn() === statusColumn && e.range.getLastColumn() === statusColumn;
  const rows = [];
  for (let row = first; row <= last; row++) {
    rows.push(row);
  }
  withDocumentLock_(() => {
    if (name === TRANSACTIONS_SHEET) {
      if (!statusOnly) {
        markChangedAfterSend_(sheet, rows);
      }
      // Only pending rows are sent: clearing a status sends its row again.
      sendTransactionRows_(sheet, rows);
    } else if (!statusOnly) {
      sendBudgetRows_(sheet, rows);
    }
  });
}

// --- Transactions ---------------------------------------------------------

/**
 * Sends pending rows: an empty or «✗» status. With rowNumbers (automatic
 * sending) only those rows are considered and incomplete rows wait; from the
 * menu every pending row is sent and an incomplete one gets «✗».
 */
function sendTransactionRows_(sheet, rowNumbers) {
  const timeZone = sheet.getParent().getSpreadsheetTimeZone();
  const pending = [];
  const result = { saved: 0, failed: 0 };
  rowsOf_(sheet, TRANSACTION_HEADER.length, rowNumbers).forEach((entry) => {
    const row = entry.values;
    if (!isPending_(row[TX.status]) || isBlank_(row, [TX.date, TX.category, TX.description, TX.amount])) {
      return;
    }
    const complete = !isBlank_(row, [TX.date]) && !isBlank_(row, [TX.category]) && !isBlank_(row, [TX.amount]);
    if (!complete) {
      if (rowNumbers === null) {
        setStatus_(sheet, entry.row, TX.status, REJECTED + ' заполните дату, категорию и сумму', result);
      }
      return;
    }
    const amount = amountValue_(row[TX.amount]);
    if (amount === null) {
      setStatus_(sheet, entry.row, TX.status, REJECTED + ' сумма должна быть числом', result);
      return;
    }
    pending.push({
      row: entry.row,
      payload: {
        date: dateText_(row[TX.date], timeZone),
        category: String(row[TX.category]).trim(),
        description: String(row[TX.description]).trim(),
        amount: amount,
      },
    });
  });
  sendAll_(pending, '/api/transactions', (entry, response) => {
    if (response.code === 201 && response.body) {
      return SAVED + ' id ' + response.body.id;
    }
    return failureStatus_(response, true);
  }, (entry, status) => setStatus_(sheet, entry.row, TX.status, status, result));
  return result;
}

// A sent expense cannot be changed in Ledger: an edit of its row is flagged.
function markChangedAfterSend_(sheet, rowNumbers) {
  rowsOf_(sheet, TRANSACTION_HEADER.length, rowNumbers).forEach((entry) => {
    const status = String(entry.values[TX.status]);
    if (status.indexOf(SAVED) === 0) {
      sheet.getRange(entry.row, TX.status + 1).setValue(
        CHANGED + ' изменено после отправки, в Ledger прежняя трата (' + status.slice(2) + ')');
    }
  });
}

// --- Budgets --------------------------------------------------------------

// Budgets are an upsert: every complete row is sent again, so the sheet sets the limits.
function sendBudgetRows_(sheet, rowNumbers) {
  const pending = [];
  const result = { saved: 0, failed: 0 };
  rowsOf_(sheet, BUDGET_HEADER.length, rowNumbers).forEach((entry) => {
    const row = entry.values;
    if (isBlank_(row, [BUDGET.category, BUDGET.limit])) {
      return;
    }
    if (isBlank_(row, [BUDGET.category]) || isBlank_(row, [BUDGET.limit])) {
      if (rowNumbers === null) {
        setStatus_(sheet, entry.row, BUDGET.status, REJECTED + ' заполните категорию и лимит', result);
      }
      return;
    }
    const limit = amountValue_(row[BUDGET.limit]);
    if (limit === null) {
      setStatus_(sheet, entry.row, BUDGET.status, REJECTED + ' лимит должен быть числом', result);
      return;
    }
    pending.push({ row: entry.row, payload: { category: String(row[BUDGET.category]).trim(), limit: limit } });
  });
  sendAll_(pending, '/api/budgets', (entry, response) => {
    if (response.code === 201) {
      return SAVED + ' лимит ' + entry.payload.limit;
    }
    // A budget is an idempotent upsert: any failure can simply be sent again.
    return REJECTED + ' ' + describeFailure_(response, false);
  }, (entry, status) => setStatus_(sheet, entry.row, BUDGET.status, status, result));
  return result;
}

// --- Report ---------------------------------------------------------------

function writeReport_(sheet, report, timeZone) {
  const last = sheet.getLastRow();
  if (last >= REPORT_FIRST_ROW) {
    sheet.getRange(REPORT_FIRST_ROW, 1, last - REPORT_FIRST_ROW + 1, REPORT_HEADER.length).clearContent();
  }
  const categories = Array.isArray(report.categories) ? report.categories : [];
  const rows = [REPORT_HEADER];
  categories.forEach((category) => {
    rows.push([
      safeText_(category.category),
      category.amount,
      category.limit === undefined ? '' : category.limit,
      category.budget_percent === undefined ? '' : category.budget_percent,
    ]);
  });
  rows.push(['Итого', report.total, '', '']);
  sheet.getRange(REPORT_FIRST_ROW, 1, rows.length, REPORT_HEADER.length).setValues(rows);
  sheet.getRange(REPORT_FIRST_ROW, 1, 1, REPORT_HEADER.length).setFontWeight('bold');
  sheet.getRange(REPORT_FIRST_ROW + rows.length - 1, 1, 1, REPORT_HEADER.length).setFontWeight('bold');
  sheet.getRange(1, 3).setValue('Обновлено ' + Utilities.formatDate(new Date(), timeZone, 'yyyy-MM-dd HH:mm'));
}

// CSV columns: id, date, category, amount, description. The header row stays text.
function exportRow_(row, index) {
  if (index === 0) {
    return row.map(safeText_);
  }
  return row.map((value, column) => {
    if ((column === 0 || column === 3) && value !== '' && isFinite(Number(value))) {
      return Number(value);
    }
    return safeText_(value);
  });
}

// --- Sheets ---------------------------------------------------------------

function transactionsSheet_(spreadsheet) {
  const sheet = sheetWithHeader_(spreadsheet, TRANSACTIONS_SHEET, TRANSACTION_HEADER);
  const rows = sheet.getMaxRows() - 1;
  sheet.getRange(2, TX.date + 1, rows, 1).setNumberFormat('yyyy-mm-dd');
  sheet.getRange(2, TX.amount + 1, rows, 1).setNumberFormat('0.00');
  return sheet;
}

function budgetsSheet_(spreadsheet) {
  const sheet = sheetWithHeader_(spreadsheet, BUDGETS_SHEET, BUDGET_HEADER);
  sheet.getRange(2, BUDGET.limit + 1, sheet.getMaxRows() - 1, 1).setNumberFormat('0.00');
  return sheet;
}

function reportSheet_(spreadsheet) {
  const sheet = sheet_(spreadsheet, REPORT_SHEET);
  const labels = sheet.getRange(1, 1, 2, 1);
  if (isBlank_(labels.getValues().map((row) => row[0]), [0, 1])) {
    labels.setValues([['С'], ['По']]).setFontWeight('bold');
  }
  sheet.getRange(1, 2, 2, 1).setNumberFormat('yyyy-mm-dd');
  return sheet;
}

// Writes the header only into an empty first row, so existing data is kept.
function sheetWithHeader_(spreadsheet, name, header) {
  const sheet = sheet_(spreadsheet, name);
  const first = sheet.getRange(1, 1, 1, header.length);
  if (isBlank_(first.getValues()[0], header.map((_, index) => index))) {
    first.setValues([header]).setFontWeight('bold');
    sheet.setFrozenRows(1);
  }
  return sheet;
}

function sheet_(spreadsheet, name) {
  return spreadsheet.getSheetByName(name) || spreadsheet.insertSheet(name);
}

// Rows below the header as {row, values}; rowNumbers limits them.
function rowsOf_(sheet, width, rowNumbers) {
  const last = sheet.getLastRow();
  if (last < 2) {
    return [];
  }
  const values = sheet.getRange(2, 1, last - 1, width).getValues();
  const rows = [];
  values.forEach((value, index) => {
    const row = index + 2;
    if (rowNumbers === null || rowNumbers.indexOf(row) !== -1) {
      rows.push({ row: row, values: value });
    }
  });
  return rows;
}

function setStatus_(sheet, row, column, status, result) {
  sheet.getRange(row, column + 1).setValue(status);
  if (status.indexOf(SAVED) === 0) {
    result.saved++;
  } else {
    result.failed++;
  }
}

// --- HTTP -----------------------------------------------------------------

/**
 * Sends one request per entry, REQUEST_BATCH at a time. statusFor turns a
 * response into a row status; without any response the outcome is unknown.
 */
function sendAll_(entries, path, statusFor, write) {
  if (entries.length === 0) {
    return;
  }
  let session;
  try {
    session = session_();
  } catch (error) {
    entries.forEach((entry) => write(entry, REJECTED + ' ' + error.message));
    return;
  }
  for (let start = 0; start < entries.length; start += REQUEST_BATCH) {
    const batch = entries.slice(start, start + REQUEST_BATCH);
    let responses;
    try {
      responses = UrlFetchApp.fetchAll(batch.map((entry) => requestParams_(session, 'post', path, entry.payload)))
        .map(parseResponse_);
    } catch (error) {
      batch.forEach((entry) => write(entry, UNKNOWN + ' нет ответа от Ledger (' + error.message +
        '): проверьте «Выгрузку», затем очистите статус для повтора'));
      continue;
    }
    batch.forEach((entry, index) => write(entry, statusFor(entry, responses[index])));
  }
}

function request_(session, method, path, payload) {
  const params = requestParams_(session, method, path, payload);
  return parseResponse_(UrlFetchApp.fetch(params.url, params));
}

function fetchJson_(url, method, path, payload, token) {
  return request_({ url: url, token: token }, method, path, payload);
}

function requestParams_(session, method, path, payload) {
  const params = { url: session.url + path, method: method, muteHttpExceptions: true, headers: {} };
  if (session.token) {
    params.headers.Authorization = 'Bearer ' + session.token;
  }
  if (payload !== null) {
    params.contentType = 'application/json';
    params.payload = JSON.stringify(payload);
  }
  return params;
}

function parseResponse_(response) {
  const text = response.getContentText();
  let body = null;
  try {
    body = JSON.parse(text);
  } catch (error) {
    body = null; // CSV, an HTML error page of a proxy or an empty body
  }
  return { code: response.getResponseCode(), text: text, body: body };
}

function session_() {
  const settings = PropertiesService.getUserProperties().getProperties();
  if (!settings.ledgerUrl || !settings.ledgerToken) {
    throw new Error('сначала подключитесь: Ledger → Подключиться…');
  }
  if (!(Number(settings.ledgerTokenExpires) > Date.now())) {
    throw new Error('срок входа истёк: Ledger → Подключиться…');
  }
  return { url: settings.ledgerUrl, token: settings.ledgerToken };
}

// An «✗» status means nothing was saved; «?» means the expense may be saved.
function failureStatus_(response, write) {
  const unknown = response.code === 500 || response.code === 504 || response.code === 524;
  return (unknown ? UNKNOWN : REJECTED) + ' ' + describeFailure_(response, write);
}

function describeFailure_(response, write) {
  const message = response.body && typeof response.body.error === 'string' ? response.body.error : '';
  switch (response.code) {
    case 400:
      return 'ошибка данных: ' + (message || 'неверный запрос');
    case 401:
      return 'вход недействителен: Ledger → Подключиться…';
    case 409:
      return message === 'budget exceeded' ? 'превышен бюджет категории' : 'конфликт: ' + message;
    case 500:
    case 504:
    case 524:
      return write
        ? 'Ledger не ответил вовремя (HTTP ' + response.code + '): проверьте «Выгрузку», затем очистите статус для повтора'
        : 'Ledger не ответил вовремя (HTTP ' + response.code + '), повторите';
    case 502:
    case 503:
    case 530:
      return 'Ledger недоступен (HTTP ' + response.code + '): проверьте стенд и туннель';
    default:
      return 'HTTP ' + response.code + (message ? ': ' + message : '');
  }
}

function describeAuthFailure_(response) {
  if (response.code === 401) {
    return 'неверный логин или пароль';
  }
  if (response.code === 409) {
    return 'такой пользователь уже есть, снимите флажок регистрации';
  }
  return describeFailure_(response, false);
}

// --- Values ---------------------------------------------------------------

function baseUrl_(value) {
  const url = String(value || '').trim().replace(/\/+$/, '');
  // http is accepted only for a local Gateway (checks of the script outside Google).
  if (!/^https:\/\/[^\s/]+$/.test(url) && !/^http:\/\/(localhost|127\.0\.0\.1)(:\d+)?$/.test(url)) {
    throw new Error('Адрес должен быть вида https://… без пути, например https://example.trycloudflare.com');
  }
  return url;
}

function isPending_(status) {
  const text = String(status).trim();
  return text === '' || text.indexOf(REJECTED) === 0;
}

function isBlank_(row, columns) {
  return columns.every((column) => row[column] === '' || row[column] === null || row[column] === undefined ||
    (typeof row[column] === 'string' && row[column].trim() === ''));
}

// A date cell holds a Date in the spreadsheet time zone; text is sent as typed.
function dateText_(value, timeZone) {
  if (Object.prototype.toString.call(value) === '[object Date]') {
    return Utilities.formatDate(value, timeZone, 'yyyy-MM-dd');
  }
  return String(value === null || value === undefined ? '' : value).trim();
}

function amountValue_(value) {
  if (typeof value === 'number') {
    return isFinite(value) ? value : null;
  }
  const text = String(value).trim().replace(/\s/g, '').replace(',', '.');
  if (!/^-?\d+(\.\d+)?$/.test(text)) {
    return null;
  }
  return Number(text);
}

// Text from Ledger is shared by every user: a leading = + - @ would make the
// cell a formula, so such text is written with an apostrophe as plain text.
function safeText_(value) {
  const text = String(value === null || value === undefined ? '' : value);
  return /^[=+\-@]/.test(text) ? "'" + text : text;
}

function currentMonth_(timeZone) {
  const month = Utilities.formatDate(new Date(), timeZone, 'yyyy-MM');
  const parts = month.split('-').map(Number);
  const lastDay = new Date(Date.UTC(parts[0], parts[1], 0)).getUTCDate();
  return { from: month + '-01', to: month + '-' + String(lastDay).padStart(2, '0') };
}

// --- Helpers --------------------------------------------------------------

function withDocumentLock_(action) {
  const lock = LockService.getDocumentLock();
  lock.waitLock(30000);
  try {
    return action();
  } finally {
    lock.releaseLock();
  }
}

function deleteAutoSendTriggers_() {
  let removed = 0;
  ScriptApp.getProjectTriggers().forEach((trigger) => {
    if (trigger.getHandlerFunction() === AUTO_SEND_HANDLER) {
      ScriptApp.deleteTrigger(trigger);
      removed++;
    }
  });
  return removed;
}

function runFromMenu_(action) {
  try {
    action();
  } catch (error) {
    const ui = SpreadsheetApp.getUi();
    ui.alert('Ledger', String(error.message || error), ui.ButtonSet.OK);
  }
}

function notify_(message) {
  SpreadsheetApp.getActive().toast(message, 'Ledger', 6);
}

function summaryText_(what, result) {
  if (result.saved + result.failed === 0) {
    return what + ': нечего отправлять';
  }
  return what + ': сохранено ' + result.saved + ', с ошибками ' + result.failed + ' (см. «Статус»)';
}

function escapeHtml_(value) {
  return String(value).replace(/[&<>"']/g, (character) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  })[character]);
}

function connectDialogHtml_(url, username) {
  return '<!DOCTYPE html><html><head><base target="_top"><style>' +
    'body{font-family:Arial,sans-serif;font-size:13px;margin:0 4px}' +
    'label{display:block;margin-top:10px}' +
    'input[type=url],input[type=text],input[type=password]{width:100%;box-sizing:border-box;padding:5px;margin-top:3px}' +
    'button{margin-top:14px;padding:6px 14px}#status{margin-top:10px;min-height:2.5em}.error{color:#c5221f}' +
    '</style></head><body><form id="form">' +
    '<label>Адрес Gateway<input type="url" name="url" required placeholder="https://….trycloudflare.com" value="' +
    escapeHtml_(url) + '"></label>' +
    '<label>Логин<input type="text" name="username" required autocomplete="username" value="' +
    escapeHtml_(username) + '"></label>' +
    '<label>Пароль<input type="password" name="password" required autocomplete="current-password"></label>' +
    '<label><input type="checkbox" name="register"> Новый пользователь: зарегистрировать</label>' +
    '<button type="submit" id="submit">Подключиться</button></form><div id="status"></div><script>' +
    'document.getElementById("form").addEventListener("submit", function (event) {' +
    '  event.preventDefault();' +
    '  var form = event.target, status = document.getElementById("status"), button = document.getElementById("submit");' +
    '  button.disabled = true; status.className = ""; status.textContent = "Подключение…";' +
    '  google.script.run' +
    '    .withSuccessHandler(function (message) { status.textContent = message; setTimeout(google.script.host.close, 1500); })' +
    '    .withFailureHandler(function (error) { button.disabled = false; status.className = "error"; status.textContent = error.message; })' +
    '    .connectLedger({ url: form.url.value, username: form.username.value, password: form.password.value, register: form.register.checked });' +
    '});</script></body></html>';
}
