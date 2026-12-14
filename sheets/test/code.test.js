'use strict';
// Checks sheets/Code.gs outside Google: `make sheets-test` (Node.js 18+).
// The live test also runs against a real Gateway when LEDGER_SHEETS_TEST_URL
// is set, for example http://localhost:8080 with `make compose-up`.

const test = require('node:test');
const assert = require('node:assert/strict');
const { loadScript, Formula } = require('./gas');

const TX_WIDTH = 5;
const BUDGET_WIDTH = 3;

// Midnight in Moscow is still the previous day in UTC: dates must use the spreadsheet time zone.
const moscowDate = (day) => new Date(`${day}T00:30:00+03:00`);

function jsonBody(request) {
  return JSON.parse(request.payload);
}

test('onOpen adds a Ledger menu whose items call existing functions', () => {
  const env = loadScript({ server: () => ({ code: 500 }) });
  env.script.onOpen();
  assert.equal(env.menus.length, 1);
  assert.equal(env.menus[0].title, 'Ledger');
  assert.deepEqual(env.menus[0].items.map((item) => item.caption), [
    'Подключиться…', 'Подготовить листы', 'Отправить новые траты', 'Отправить бюджеты',
    'Обновить отчёт', 'Выгрузить все траты (CSV)', 'Включить автоотправку', 'Выключить автоотправку',
  ]);
  for (const item of env.menus[0].items) {
    assert.equal(typeof env.script[item.handler], 'function', `${item.handler} is not a function`);
  }
});

test('connecting registers when asked, logs in and keeps the token but not the password', () => {
  const env = loadScript({
    server: (request) => (request.url.endsWith('/register')
      ? { code: 201, body: { id: 3, username: 'alice' } }
      : { code: 200, body: { access_token: 'jwt-1', token_type: 'Bearer', expires_in: 86400 } }),
  });
  const message = env.script.connectLedger({
    url: ' https://abc.trycloudflare.com/ ', username: ' alice ', password: 'correct horse', register: true,
  });
  assert.equal(message, 'Подключено: alice → https://abc.trycloudflare.com');
  assert.deepEqual(env.requests.map((request) => `${request.method} ${request.url}`), [
    'post https://abc.trycloudflare.com/api/auth/register',
    'post https://abc.trycloudflare.com/api/auth/login',
  ]);
  assert.deepEqual(jsonBody(env.requests[1]), { username: 'alice', password: 'correct horse' });
  assert.equal(env.requests[1].headers.Authorization, undefined);
  assert.equal(env.properties.ledgerUrl, 'https://abc.trycloudflare.com');
  assert.equal(env.properties.ledgerToken, 'jwt-1');
  assert.ok(Number(env.properties.ledgerTokenExpires) > Date.now() + 86000 * 1000);
  assert.ok(!Object.values(env.properties).some((value) => value.includes('correct horse')), 'password stored');
});

test('connecting reports wrong credentials and rejects unsafe addresses without a request', () => {
  const env = loadScript({ server: () => ({ code: 401, body: { error: 'invalid username or password' } }) });
  assert.throws(() => env.script.connectLedger({ url: 'https://a.example', username: 'bob', password: 'x' }),
    /Вход не удался: неверный логин или пароль/);
  const before = env.requests.length;
  for (const url of ['http://a.example', 'https://a.example/api', 'ftp://a.example', '']) {
    assert.throws(() => env.script.connectLedger({ url, username: 'bob', password: 'x' }), /Адрес должен быть/);
  }
  assert.equal(env.requests.length, before);
  assert.equal(env.properties.ledgerToken, undefined);
});

test('the connection dialog escapes stored values', () => {
  const env = loadScript({ server: () => ({ code: 500 }) });
  env.properties.ledgerUrl = 'https://a.example/"><script>alert(1)</script>';
  env.script.showConnectDialog();
  assert.equal(env.dialogs.length, 1);
  assert.ok(!env.dialogs[0].html.includes('"><script>alert(1)'));
  assert.ok(env.dialogs[0].html.includes('&quot;&gt;&lt;script&gt;'));
});

test('sending transactions sends only pending rows and writes a status for each', () => {
  const env = loadScript({
    server: (request) => {
      const body = jsonBody(request);
      switch (body.category) {
        case 'еда': return body.amount === 450 ? { code: 201, body: { id: 7 } } : { code: 409, body: { error: 'budget exceeded' } };
        case 'даты': return { code: 400, body: { error: 'invalid input: date must be a valid YYYY-MM-DD' } };
        case 'кафе': return { code: 504, body: { error: 'request timed out' } };
        case 'повтор': return { code: 201, body: { id: 8 } };
        default: throw new Error(`unexpected ${request.payload}`);
      }
    },
  });
  env.connect();
  env.script.prepareSheets();
  const sheet = env.sheet('Траты');
  sheet.type(2, [moscowDate('2026-11-20'), 'еда', 'обед', 450, '']);
  sheet.type(3, [moscowDate('2026-11-21'), 'еда', '', 100, '']);
  sheet.type(4, ['2026-02-30', 'даты', '', 5, '']);
  sheet.type(5, [moscowDate('2026-11-22'), 'транспорт', '', 'много', '']);
  sheet.type(6, ['', 'книги', '', '', '']);
  sheet.type(7, [moscowDate('2026-11-23'), 'кафе', '', '12,5', '']);
  sheet.type(8, [moscowDate('2026-11-01'), 'старое', '', 1, '✓ id 1']);
  sheet.type(9, [moscowDate('2026-11-02'), 'неясно', '', 1, '? Ledger не ответил вовремя']);
  sheet.type(10, [moscowDate('2026-11-03'), 'изменено', '', 1, '⚠ изменено после отправки']);
  sheet.type(11, [moscowDate('2026-11-24'), 'повтор', 'исправлено', 3, '✗ превышен бюджет категории']);

  env.script.sendNewTransactions();

  assert.deepEqual(env.requests.map(jsonBody), [
    { date: '2026-11-20', category: 'еда', description: 'обед', amount: 450 },
    { date: '2026-11-21', category: 'еда', description: '', amount: 100 },
    { date: '2026-02-30', category: 'даты', description: '', amount: 5 },
    { date: '2026-11-23', category: 'кафе', description: '', amount: 12.5 },
    { date: '2026-11-24', category: 'повтор', description: 'исправлено', amount: 3 },
  ]);
  for (const request of env.requests) {
    assert.equal(request.url, 'https://ledger.example/api/transactions');
    assert.equal(request.method, 'post');
    assert.equal(request.headers.Authorization, 'Bearer token-1');
    assert.equal(request.muteHttpExceptions, true);
  }
  assert.deepEqual(sheet.rows(2, TX_WIDTH).map((row) => row[4]), [
    '✓ id 7',
    '✗ превышен бюджет категории',
    '✗ ошибка данных: invalid input: date must be a valid YYYY-MM-DD',
    '✗ сумма должна быть числом',
    '✗ заполните дату, категорию и сумму',
    '? Ledger не ответил вовремя (HTTP 504): проверьте «Выгрузку», затем очистите статус для повтора',
    '✓ id 1',
    '? Ledger не ответил вовремя',
    '⚠ изменено после отправки',
    '✓ id 8',
  ]);
  assert.deepEqual(env.spreadsheet.toasts.slice(-1), ['Траты: сохранено 2, с ошибками 5 (см. «Статус»)']);
  assert.equal(env.lock.acquired, 1);
  assert.equal(env.lock.held, false);
});

test('requests go out in batches of 20 and a network failure leaves the outcome unknown', () => {
  let calls = 0;
  const env = loadScript({
    server: () => {
      calls++;
      if (calls > 40) {
        throw new Error('DNS error: ledger.example');
      }
      return { code: 201, body: { id: calls } };
    },
  });
  env.connect();
  env.script.prepareSheets();
  const sheet = env.sheet('Траты');
  for (let row = 2; row < 47; row++) {
    sheet.type(row, [moscowDate('2026-11-20'), 'еда', '', 1, '']);
  }
  env.script.sendNewTransactions();
  assert.deepEqual(env.batches, [20, 20, 5]);
  const statuses = sheet.rows(2, TX_WIDTH).map((row) => row[4]);
  assert.equal(statuses.filter((status) => status.startsWith('✓ id ')).length, 40);
  assert.deepEqual(statuses.slice(40), Array(5).fill(
    '? нет ответа от Ledger (DNS error: ledger.example): проверьте «Выгрузку», затем очистите статус для повтора'));
});

test('without a valid login nothing is sent and rows say how to connect', () => {
  for (const [name, setup, message] of [
    ['not connected', () => {}, '✗ сначала подключитесь: Ledger → Подключиться…'],
    ['expired', (env) => { env.connect(); env.properties.ledgerTokenExpires = String(Date.now() - 1000); },
      '✗ срок входа истёк: Ledger → Подключиться…'],
  ]) {
    const env = loadScript({ server: () => { throw new Error('no request expected'); } });
    setup(env);
    env.script.prepareSheets();
    env.sheet('Траты').type(2, [moscowDate('2026-11-20'), 'еда', '', 1, '']);
    env.script.sendNewTransactions();
    assert.equal(env.requests.length, 0, name);
    assert.equal(env.sheet('Траты').getRange(2, 5).getValue(), message, name);
  }
});

test('budgets are sent as an upsert of every complete row', () => {
  const env = loadScript({
    server: (request) => (jsonBody(request).category === 'медленно'
      ? { code: 504, body: { error: 'request timed out' } }
      : { code: 201, body: jsonBody(request) }),
  });
  env.connect();
  env.script.prepareSheets();
  const sheet = env.sheet('Бюджеты');
  sheet.type(2, ['еда', 500, '✓ лимит 400']);
  sheet.type(3, ['книги', 'x', '']);
  sheet.type(4, ['', 100, '']);
  sheet.type(5, ['медленно', '1 000,5', '']);
  env.script.sendBudgets();
  assert.deepEqual(env.requests.map((request) => [request.url, jsonBody(request)]), [
    ['https://ledger.example/api/budgets', { category: 'еда', limit: 500 }],
    ['https://ledger.example/api/budgets', { category: 'медленно', limit: 1000.5 }],
  ]);
  assert.deepEqual(sheet.rows(2, BUDGET_WIDTH).map((row) => row[2]), [
    '✓ лимит 500',
    '✗ лимит должен быть числом',
    '✗ заполните категорию и лимит',
    '✗ Ledger не ответил вовремя (HTTP 504), повторите',
  ]);
});

test('the report defaults to the current month and replaces the previous table', () => {
  const env = loadScript({
    now: '2026-02-10T12:00:00+03:00',
    server: () => ({
      code: 200,
      body: {
        from: '2026-02-01', to: '2026-02-28', total: 1239.5,
        categories: [
          { category: '=HYPERLINK("https://evil.example")', amount: 1 },
          { category: 'еда', amount: 450.5, limit: 500, budget_percent: 90.1 },
          { category: 'книги', amount: 0, limit: 1000, budget_percent: 0 },
          { category: 'транспорт', amount: 788 },
        ],
      },
    }),
  });
  env.connect();
  env.script.prepareSheets();
  const sheet = env.sheet('Отчёт');
  for (let row = 4; row < 20; row++) {
    sheet.type(row, ['старая строка', 1, 2, 3]);
  }
  env.script.refreshReport();
  assert.equal(env.requests[0].url, 'https://ledger.example/api/reports/summary?from=2026-02-01&to=2026-02-28');
  assert.equal(env.requests[0].method, 'get');
  assert.equal(env.requests[0].payload, undefined);
  assert.deepEqual([sheet.getRange(1, 2).getValue(), sheet.getRange(2, 2).getValue()], ['2026-02-01', '2026-02-28']);
  assert.deepEqual(sheet.rows(4, 4), [
    ['Категория', 'Сумма', 'Лимит', '% бюджета'],
    ['=HYPERLINK("https://evil.example")', 1, '', ''],
    ['еда', 450.5, 500, 90.1],
    ['книги', 0, 1000, 0],
    ['транспорт', 788, '', ''],
    ['Итого', 1239.5, '', ''],
  ]);
  assert.ok(!(sheet.raw(5, 1) instanceof Formula), 'a category from Ledger became a formula');
  assert.equal(sheet.getLastRow(), 9, 'rows of the previous report remain');
});

test('the report uses the dates in B1 and B2 and shows API errors in an alert', () => {
  const env = loadScript({ server: () => ({ code: 401, body: { error: 'token expired' } }) });
  env.connect();
  env.script.prepareSheets();
  const sheet = env.sheet('Отчёт');
  sheet.getRange(1, 2, 2, 1).setValues([[moscowDate('2026-11-01')], ['2026-11-30']]);
  env.script.refreshReport();
  assert.equal(env.requests[0].url, 'https://ledger.example/api/reports/summary?from=2026-11-01&to=2026-11-30');
  assert.deepEqual(env.alerts, ['Отчёт не получен: вход недействителен: Ledger → Подключиться…']);
});

test('menu actions without a connection explain how to connect', () => {
  const env = loadScript({ server: () => { throw new Error('no request expected'); } });
  env.script.refreshReport();
  env.script.exportTransactions();
  assert.deepEqual(env.alerts, [
    'сначала подключитесь: Ledger → Подключиться…',
    'сначала подключитесь: Ledger → Подключиться…',
  ]);
});

test('the CSV export fills its sheet with numbers and literal text', () => {
  const csv = 'id,date,category,amount,description\n' +
    '1,2026-11-06,grpc-еда,450,ланч\n' +
    '2,2026-11-07,grpc-еда,30.5,"с запятой, в ""кавычках"""\n' +
    '3,,старое,1,=1+1\n';
  const env = loadScript({ server: () => ({ code: 200, body: csv }) });
  env.connect();
  const old = env.spreadsheet.insertSheet('Выгрузка');
  old.type(10, ['прежняя выгрузка']);
  env.script.exportTransactions();
  assert.equal(env.requests[0].url, 'https://ledger.example/api/transactions/export.csv');
  const sheet = env.sheet('Выгрузка');
  assert.deepEqual(sheet.rows(1, 5), [
    ['id', 'date', 'category', 'amount', 'description'],
    [1, '2026-11-06', 'grpc-еда', 450, 'ланч'],
    [2, '2026-11-07', 'grpc-еда', 30.5, 'с запятой, в "кавычках"'],
    [3, '', 'старое', 1, '=1+1'],
  ]);
  assert.ok(!(sheet.raw(4, 5) instanceof Formula), 'a description from Ledger became a formula');
  assert.deepEqual(env.spreadsheet.toasts.slice(-1), ['Выгружено трат: 3']);
});

test('automatic sending: one trigger, complete rows only, edits of sent rows are flagged', () => {
  let id = 100;
  const env = loadScript({ server: () => ({ code: 201, body: { id: ++id } }) });
  env.connect();
  env.script.prepareSheets();
  env.script.enableAutoSend();
  env.script.enableAutoSend();
  assert.deepEqual(env.triggers.map((trigger) => trigger.getHandlerFunction()), ['onLedgerEdit']);

  const sheet = env.sheet('Траты');
  sheet.type(2, [moscowDate('2026-11-20')]);
  env.edit(sheet, 2, 1);
  assert.equal(env.requests.length, 0, 'an incomplete row was sent');
  assert.equal(sheet.getRange(2, 5).getValue(), '');

  sheet.type(2, [moscowDate('2026-11-20'), 'еда', '', 30]);
  env.edit(sheet, 2, 4);
  assert.equal(env.requests.length, 1);
  assert.equal(sheet.getRange(2, 5).getValue(), '✓ id 101');

  sheet.type(2, [moscowDate('2026-11-20'), 'еда', 'обед', 30]);
  env.edit(sheet, 2, 3);
  assert.equal(env.requests.length, 1, 'a sent row was sent again');
  assert.equal(sheet.getRange(2, 5).getValue(), '⚠ изменено после отправки, в Ledger прежняя трата (id 101)');

  // A pasted block sends every complete row of it; other rows are not touched.
  sheet.type(3, [moscowDate('2026-11-21'), 'кафе', '', 5, '']);
  sheet.type(4, [moscowDate('2026-11-22'), 'кафе', '', 6, '']);
  sheet.type(5, [moscowDate('2026-11-23'), 'не в правке', '', 7, '']);
  env.edit(sheet, 3, 1, 2, 4);
  assert.deepEqual(sheet.rows(3, TX_WIDTH).map((row) => row[4]), ['✓ id 102', '✓ id 103', '']);

  // Clearing an unknown status sends its row again; editing the header does nothing.
  sheet.getRange(5, 5).setValue('? нет ответа');
  sheet.type(5, [moscowDate('2026-11-23'), 'не в правке', '', 7, '']);
  env.edit(sheet, 5, 5);
  assert.equal(sheet.getRange(5, 5).getValue(), '✓ id 104');
  env.edit(sheet, 1, 1, 1, 5);
  env.edit(env.sheet('Отчёт'), 5, 1);
  assert.equal(env.requests.length, 4);

  const budgets = env.sheet('Бюджеты');
  budgets.type(2, ['еда', 500]);
  env.edit(budgets, 2, 2);
  assert.equal(budgets.getRange(2, 3).getValue(), '✓ лимит 500');
  assert.equal(env.lock.held, false);

  env.script.disableAutoSend();
  assert.equal(env.triggers.length, 0);
});

const liveUrl = process.env.LEDGER_SHEETS_TEST_URL;

test('live: the spreadsheet works against a real Gateway', { skip: !liveUrl && 'set LEDGER_SHEETS_TEST_URL, e.g. http://localhost:8080' }, () => {
  const env = loadScript();
  const stamp = `${Date.now()}`;
  const year = 3000 + (Number(stamp.slice(-6)) % 900); // a far-future month only this run uses
  const food = `sheets-еда-${stamp}`;
  const cafe = `sheets-кафе-${stamp}`;
  const day = (n) => `${year}-03-${String(n).padStart(2, '0')}`;

  env.script.connectLedger({ url: liveUrl, username: `sheets-${stamp}`, password: 'correct horse', register: true });
  env.script.prepareSheets();
  assert.deepEqual(env.alerts, []);

  const budgets = env.sheet('Бюджеты');
  budgets.type(2, [food, 500, '']);
  env.script.sendBudgets();
  assert.equal(budgets.getRange(2, 3).getValue(), '✓ лимит 500');

  const sheet = env.sheet('Траты');
  sheet.type(2, [day(1), food, 'обед', 450, '']);
  sheet.type(3, [day(2), food, '', 100, '']);
  sheet.type(4, ['3000-02-30', food, '', 1, '']);
  env.script.sendNewTransactions();
  const statuses = sheet.rows(2, TX_WIDTH).map((row) => row[4]);
  assert.match(statuses[0], /^✓ id \d+$/);
  assert.equal(statuses[1], '✗ превышен бюджет категории');
  assert.equal(statuses[2], '✗ ошибка данных: invalid input: date must be a valid YYYY-MM-DD');

  const report = env.sheet('Отчёт');
  report.getRange(1, 2, 2, 1).setValues([[day(1)], [day(31)]]);
  env.script.refreshReport();
  assert.deepEqual(env.alerts, []);
  const rowOf = (category) => report.rows(4, 4).find((row) => row[0] === category);
  assert.deepEqual(rowOf(food), [food, 450, 500, 90]);

  // Automatic sending, then the report shows the new expense at once (cache invalidation).
  env.script.enableAutoSend();
  sheet.type(5, [day(3), cafe, '', 12.5, '']);
  env.edit(sheet, 5, 4);
  assert.match(sheet.getRange(5, 5).getValue(), /^✓ id \d+$/);
  env.script.refreshReport();
  assert.deepEqual(rowOf(cafe), [cafe, 12.5, '', '']);
  assert.ok(report.rows(4, 4).some((row) => row[0] === 'Итого'));

  env.script.exportTransactions();
  assert.deepEqual(env.alerts, []);
  const exported = env.sheet('Выгрузка').rows(2, 5)
    .filter((row) => row[2] === food || row[2] === cafe)
    .map((row) => [row[1], row[2], row[3], row[4]])
    .sort((a, b) => a[0].localeCompare(b[0]));
  assert.deepEqual(exported, [
    [day(1), food, 450, 'обед'],
    [day(3), cafe, 12.5, ''],
  ]);
});
