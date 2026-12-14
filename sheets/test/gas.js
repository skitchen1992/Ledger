'use strict';
// A minimal Google Apps Script runtime for running sheets/Code.gs in Node.js.
// It covers only the services and methods Code.gs uses, with the documented
// behaviour that matters to it: a string starting with "=" becomes a formula,
// a leading apostrophe keeps text literal, edits made by the script do not
// fire edit triggers, fetch throws on a network failure.

const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { execFileSync } = require('node:child_process');

const CODE = fs.readFileSync(path.join(__dirname, '..', 'Code.gs'), 'utf8');

class Formula {
  constructor(text) {
    this.text = text;
  }
}

class Range {
  constructor(sheet, row, column, rows, columns) {
    if (row < 1 || column < 1 || rows < 1 || columns < 1) {
      throw new Error(`invalid range ${row},${column},${rows},${columns}`);
    }
    Object.assign(this, { sheet, row, column, rows, columns });
  }

  getSheet() { return this.sheet; }
  getRow() { return this.row; }
  getLastRow() { return this.row + this.rows - 1; }
  getColumn() { return this.column; }
  getLastColumn() { return this.column + this.columns - 1; }

  getValues() {
    return Array.from({ length: this.rows }, (_, r) =>
      Array.from({ length: this.columns }, (_, c) => this.sheet.value(this.row + r, this.column + c)));
  }

  getValue() { return this.sheet.value(this.row, this.column); }

  setValues(values) {
    if (values.length !== this.rows || values.some((row) => row.length !== this.columns)) {
      throw new Error(`setValues: ${values.length}x${values[0] && values[0].length} into ${this.rows}x${this.columns}`);
    }
    values.forEach((row, r) => row.forEach((value, c) => this.sheet.write(this.row + r, this.column + c, value)));
    return this;
  }

  setValue(value) {
    for (let r = 0; r < this.rows; r++) {
      for (let c = 0; c < this.columns; c++) {
        this.sheet.write(this.row + r, this.column + c, value);
      }
    }
    return this;
  }

  clearContent() { return this.setValue(''); }
  setNumberFormat(format) { this.sheet.formats.push({ row: this.row, column: this.column, format }); return this; }
  setFontWeight() { return this; }
}

class Sheet {
  constructor(spreadsheet, name) {
    this.spreadsheet = spreadsheet;
    this.name = name;
    this.cells = new Map();
    this.formats = [];
    this.frozenRows = 0;
  }

  getName() { return this.name; }
  getParent() { return this.spreadsheet; }
  getMaxRows() { return 1000; }
  setFrozenRows(rows) { this.frozenRows = rows; }
  clearContents() { this.cells.clear(); }

  getRange(row, column, rows = 1, columns = 1) { return new Range(this, row, column, rows, columns); }

  getLastRow() {
    let last = 0;
    for (const [key, value] of this.cells) {
      if (value !== '') {
        last = Math.max(last, Number(key.split(',')[0]));
      }
    }
    return last;
  }

  value(row, column) {
    const value = this.cells.has(`${row},${column}`) ? this.cells.get(`${row},${column}`) : '';
    return value instanceof Formula ? value.text : value;
  }

  // What the cell holds: a Formula when text starting with "=" was written.
  raw(row, column) { return this.cells.get(`${row},${column}`); }

  write(row, column, value) {
    if (typeof value === 'string' && value.startsWith("'")) {
      value = value.slice(1); // an apostrophe makes the rest literal text
    } else if (typeof value === 'string' && value.startsWith('=')) {
      value = new Formula(value);
    }
    this.cells.set(`${row},${column}`, value);
  }

  // Test helpers: what a person types (no trigger fires by itself).
  type(row, values) {
    values.forEach((value, index) => this.cells.set(`${row},${index + 1}`, value));
  }

  rows(fromRow, width) {
    return this.getRange(fromRow, 1, Math.max(this.getLastRow() - fromRow + 1, 1), width).getValues();
  }
}

class Spreadsheet {
  constructor(timeZone) {
    this.timeZone = timeZone;
    this.sheets = new Map();
    this.toasts = [];
  }

  getSheetByName(name) { return this.sheets.get(name) || null; }

  insertSheet(name) {
    if (this.sheets.has(name)) {
      throw new Error(`sheet ${name} exists`);
    }
    const sheet = new Sheet(this, name);
    this.sheets.set(name, sheet);
    return sheet;
  }

  getSpreadsheetTimeZone() { return this.timeZone; }
  toast(message) { this.toasts.push(message); }
}

function formatDate(date, timeZone, format) {
  const parts = {};
  new Intl.DateTimeFormat('en-CA', {
    timeZone, year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
  }).formatToParts(date).forEach((part) => { parts[part.type] = part.value; });
  return format.replace('yyyy', parts.year).replace('MM', parts.month).replace('dd', parts.day)
    .replace('HH', parts.hour).replace('mm', parts.minute);
}

// RFC 4180; a trailing line break yields a last row with one empty value.
function parseCsv(text) {
  const rows = [[]];
  let value = '';
  let quoted = false;
  for (let i = 0; i < text.length; i++) {
    const character = text[i];
    if (quoted) {
      if (character === '"' && text[i + 1] === '"') { value += '"'; i++; }
      else if (character === '"') { quoted = false; }
      else { value += character; }
    } else if (character === '"') { quoted = true; }
    else if (character === ',') { rows[rows.length - 1].push(value); value = ''; }
    else if (character === '\n') { rows[rows.length - 1].push(value); value = ''; rows.push([]); }
    else if (character !== '\r') { value += character; }
  }
  rows[rows.length - 1].push(value);
  return rows;
}

function response(code, text) {
  return { getResponseCode: () => code, getContentText: () => text };
}

// A request through curl to a real Gateway; curl fails like UrlFetchApp on a network error.
function curlFetch(request) {
  const args = ['-sS', '--max-time', '20', '-X', request.method.toUpperCase(), '-w', '\n%{http_code}'];
  Object.entries(request.headers || {}).forEach(([name, value]) => args.push('-H', `${name}: ${value}`));
  if (request.payload !== undefined) {
    args.push('-H', `Content-Type: ${request.contentType}`, '--data-binary', request.payload);
  }
  args.push(request.url);
  const output = execFileSync('curl', args, { encoding: 'utf8' });
  const split = output.lastIndexOf('\n');
  return response(Number(output.slice(split + 1)), output.slice(0, split));
}

/**
 * Loads Code.gs into a fresh context. server(request) answers requests with
 * {code, body} (body: an object for JSON or a string) or throws; without it
 * requests go to a real Gateway through curl.
 */
function loadScript({ server, timeZone = 'Europe/Moscow', now } = {}) {
  const spreadsheet = new Spreadsheet(timeZone);
  const properties = {};
  const requests = [];
  const batches = [];
  const alerts = [];
  const dialogs = [];
  const menus = [];
  const triggers = [];
  const lock = { held: false, acquired: 0 };
  let triggerId = 0;

  const fetchOne = (request) => {
    requests.push(request);
    if (!server) {
      return curlFetch(request);
    }
    const answer = server(request);
    const text = typeof answer.body === 'string' ? answer.body : JSON.stringify(answer.body === undefined ? {} : answer.body);
    return response(answer.code, text);
  };

  const ui = {
    ButtonSet: { OK: 'OK' },
    createMenu(title) {
      const menu = { title, items: [] };
      const builder = {
        addItem(caption, handler) { menu.items.push({ caption, handler }); return builder; },
        addSeparator() { return builder; },
        addToUi() { menus.push(menu); },
      };
      return builder;
    },
    alert(title, message) { alerts.push(message === undefined ? title : message); return 'OK'; },
    showModalDialog(output, title) { dialogs.push({ title, html: output.content }); },
  };

  const globals = {
    console,
    SpreadsheetApp: { getActive: () => spreadsheet, getUi: () => ui },
    HtmlService: {
      createHtmlOutput(content) {
        const output = { content, setWidth: () => output, setHeight: () => output };
        return output;
      },
    },
    PropertiesService: {
      getUserProperties: () => ({
        getProperties: () => ({ ...properties }),
        setProperties(values) { Object.entries(values).forEach(([key, value]) => { properties[key] = String(value); }); },
      }),
    },
    UrlFetchApp: {
      fetch(url, params) { return fetchOne({ ...params, url }); },
      fetchAll(list) {
        batches.push(list.length);
        return list.map(fetchOne);
      },
    },
    Utilities: { formatDate, parseCsv },
    LockService: {
      getDocumentLock: () => ({
        waitLock() {
          if (lock.held) {
            throw new Error('document lock is already held: nested lock');
          }
          lock.held = true;
          lock.acquired++;
        },
        releaseLock() { lock.held = false; },
      }),
    },
    ScriptApp: {
      newTrigger(handler) {
        return {
          forSpreadsheet: () => ({
            onEdit: () => ({
              create() {
                const id = String(++triggerId);
                const trigger = { getHandlerFunction: () => handler, getUniqueId: () => id };
                triggers.push(trigger);
                return trigger;
              },
            }),
          }),
        };
      },
      getProjectTriggers: () => triggers.slice(),
      deleteTrigger(trigger) { triggers.splice(triggers.indexOf(trigger), 1); },
    },
  };
  if (now) {
    // Date.now() and new Date() see a fixed moment; other Date use is unchanged.
    const RealDate = Date;
    globals.Date = class extends RealDate {
      constructor(...args) { super(...(args.length ? args : [now])); }
      static now() { return new RealDate(now).getTime(); }
    };
  }

  const context = vm.createContext(globals);
  vm.runInContext(CODE, context, { filename: 'Code.gs' });

  return {
    script: context,
    spreadsheet,
    properties,
    requests,
    batches,
    alerts,
    dialogs,
    menus,
    triggers,
    lock,
    sheet: (name) => spreadsheet.getSheetByName(name),
    // Fires the installable edit trigger like a person editing these cells.
    edit(sheet, row, column, rows = 1, columns = 1) {
      context.onLedgerEdit({ range: sheet.getRange(row, column, rows, columns) });
    },
    connect(url = 'https://ledger.example') {
      properties.ledgerUrl = url;
      properties.ledgerUser = 'alice';
      properties.ledgerToken = 'token-1';
      properties.ledgerTokenExpires = String(Date.now() + 3600 * 1000);
    },
  };
}

module.exports = { loadScript, Formula };
