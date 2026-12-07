// Run with: node --test scripts/meme-upload.test.cjs
// The meme upload form sends one request per file through XMLHttpRequest,
// retries what is worth retrying, names each file that failed and why, and
// always leaves its busy state at the end.
const assert = require("node:assert/strict");
const { test } = require("node:test");
const vm = require("node:vm");
const { readAppSource, extractAll } = require("./app-source.cjs");

const source = readAppSource();
const uploadSource = extractAll(source, [
  "uploadTooLargeMessage", "readAPIErrorMessage", "apiErrorMessageFromBody",
  "isModalBusy", "setModalBusyState", "formatSize",
  "MEME_UPLOAD_CONCURRENCY", "MEME_UPLOAD_MAX_ATTEMPTS", "MEME_UPLOAD_RETRY_DELAYS_MS", "CLOUDFLARE_MAX_UPLOAD_BYTES",
  "buildMemeUploadFormData", "sendMemeUploadRequest", "waitForMemeUploadRetry",
  "memeUploadOutcome", "memeUploadMayHaveSaved", "uploadOneMemeFile", "runMemeUploadBatch",
  "memeUploadProgress", "describeActiveMemeUpload", "renderMemeUploadProgress",
  "summarizeMemeUploadBatch", "describeMemeUploadSummary", "finishMemeUploadBatch", "submitUploadForm",
]);

const MB = 1000 * 1000;
const MiB = 1024 * 1024;
const CLOUDFLARE_413_PAGE = "<html>\r\n<head><title>413 Request Entity Too Large</title></head>\r\n<body>\r\n<center><h1>413 Request Entity Too Large</h1></center>\r\n<hr><center>cloudflare</center>\r\n</body>\r\n</html>\r\n";

// Values made inside the vm context have that context's prototypes, which
// assert.deepEqual tells apart from this file's; compare them as plain data.
const plain = (value) => JSON.parse(JSON.stringify(value));

const fakeFile = (name, size = 1000) => ({ name, size, type: "image/png" });

// FakeFormData records what was appended; built from a form, it starts with
// the form's fields.
class FakeFormData {
  constructor(form) {
    this.entries = form ? [...form.fields] : [];
  }
  append(name, value, filename) {
    this.entries.push(filename === undefined ? [name, value] : [name, value, filename]);
  }
  [Symbol.iterator]() {
    return this.entries.map(([name, value]) => [name, value])[Symbol.iterator]();
  }
}

const classList = (...initial) => {
  const names = new Set(initial);
  return {
    toggle(name, force) {
      const on = force === undefined ? !names.has(name) : force;
      if (on) names.add(name);
      else names.delete(name);
    },
    contains: (name) => names.has(name),
  };
};

const json = (status, payload) => ({ status, contentType: "application/json", body: JSON.stringify(payload) });
const created = (name) => json(201, { memes: [{ id: `id-${name}`, originalName: name }], created: 1, duplicates: [], skipped: 0, failed: [] });
const duplicate = (name) => json(200, { memes: [], created: 0, duplicates: [{ filename: name, existing: { id: `old-${name}` }, pending_delete: false }], skipped: 1, failed: [] });
const text = (status, body) => ({ status, contentType: "text/plain; charset=utf-8", body });
const NETWORK_ERROR = { status: 0, contentType: "", body: "" };

function uploadContext(globals = {}) {
  const context = vm.createContext({
    console: { error() {}, warn() {} },
    FormData: FakeFormData,
    window: { setTimeout: (fn) => setImmediate(fn) },
    ...globals,
  });
  vm.runInContext(uploadSource, context);
  return context;
}

// scriptedSend answers each file's attempts from replies[file name] in turn,
// reporting progress and the last byte sent first, as the browser would. It
// records every request and the most that were in flight at once.
function scriptedSend(replies) {
  const calls = [];
  let inFlight = 0;
  const send = async (formData, { onProgress, onSent } = {}) => {
    const entries = formData.entries;
    const file = entries.find(([name]) => name === "file")[1];
    calls.push({ file: file.name, entries });
    inFlight += 1;
    send.maxInFlight = Math.max(send.maxInFlight, inFlight);
    await new Promise((resolve) => setImmediate(resolve));
    const reply = replies[file.name].shift();
    if (reply !== NETWORK_ERROR || reply.afterSent) {
      onProgress?.(file.size / 2, file.size);
      onSent?.();
    }
    inFlight -= 1;
    return reply.result || reply;
  };
  send.calls = calls;
  send.maxInFlight = 0;
  return send;
}

// A connection that drops after the last byte went out.
const LOST_AFTER_SENT = { afterSent: true, result: NETWORK_ERROR };

async function runBatch(files, replies, options = {}) {
  const context = uploadContext();
  const send = scriptedSend(replies);
  const waits = [];
  const batch = await context.runMemeUploadBatch(files, {
    fields: [["tags", "cats, dogs"], ["notes", "from the group chat"]],
    send,
    wait: async (ms) => { waits.push(ms); },
    ...options,
  });
  return { context, send, waits, batch, summary: context.summarizeMemeUploadBatch(batch) };
}

test("each selected file goes up in its own request, with the form's tags and notes", async () => {
  const files = [fakeFile("a.png"), fakeFile("b.mp4"), fakeFile("c.gif")];
  const { send, summary } = await runBatch(files, {
    "a.png": [created("a.png")], "b.mp4": [created("b.mp4")], "c.gif": [created("c.gif")],
  });
  assert.deepEqual(send.calls.map((call) => call.file).sort(), ["a.png", "b.mp4", "c.gif"]);
  for (const call of send.calls) {
    const file = files.find((candidate) => candidate.name === call.file);
    // The fields come before the file, and each request carries one file.
    assert.deepEqual(call.entries, [["tags", "cats, dogs"], ["notes", "from the group chat"], ["file", file, file.name]]);
  }
  assert.equal(summary.created.length, 3);
});

test("no more than two files upload at a time", async () => {
  const names = ["1.png", "2.png", "3.png", "4.png", "5.png"];
  const { send } = await runBatch(names.map((name) => fakeFile(name)), Object.fromEntries(names.map((name) => [name, [created(name)]])));
  assert.equal(send.calls.length, 5);
  assert.equal(send.maxInFlight, 2);
});

test("a dropped connection and a 5xx are retried twice more, with a short backoff", async () => {
  const { send, waits, summary } = await runBatch([fakeFile("flaky.mp4"), fakeFile("broken.mp4")], {
    "flaky.mp4": [NETWORK_ERROR, text(502, "bad gateway"), created("flaky.mp4")],
    "broken.mp4": [text(500, "failed to save meme\n"), text(503, "maintenance"), text(500, "failed to save meme\n")],
  });
  assert.equal(send.calls.filter((call) => call.file === "flaky.mp4").length, 3);
  assert.equal(send.calls.filter((call) => call.file === "broken.mp4").length, 3);
  assert.deepEqual(plain(summary.created.map((meme) => meme.originalName)), ["flaky.mp4"]);
  assert.deepEqual(plain(summary.failures.map((failure) => failure.message)), ["broken.mp4 could not be uploaded: failed to save meme."]);
  assert.deepEqual(waits.sort(), [1500, 1500, 4000, 4000]);
});

test("a connection that keeps failing gives up after three attempts and says so", async () => {
  const { send, summary } = await runBatch([fakeFile("cat.png")], { "cat.png": [NETWORK_ERROR, NETWORK_ERROR, NETWORK_ERROR] });
  assert.equal(send.calls.length, 3);
  assert.match(summary.failures[0].message, /^cat\.png could not be uploaded because the connection failed/);
});

test("a 429 is retried, since the rate limiter refills within the backoff", async () => {
  const { send, summary } = await runBatch([fakeFile("cat.png")], {
    "cat.png": [{ status: 429, contentType: "application/json", body: '{"error":"too many requests; slow down and try again shortly"}' }, created("cat.png")],
  });
  assert.equal(send.calls.length, 2);
  assert.equal(summary.created.length, 1);
});

test("other 4xx answers are not retried and keep the server's message", async () => {
  for (const [status, body, message] of [
    [400, "invalid multipart request\n", "bad.png could not be uploaded: invalid multipart request."],
    [404, "", "bad.png could not be uploaded: the server answered 404."],
    [415, "unsupported file type.", "bad.png could not be uploaded: unsupported file type."],
    [413, "upload exceeds size limit\n", "bad.png is larger than the server's upload limit."],
  ]) {
    const { send, summary } = await runBatch([fakeFile("bad.png")], { "bad.png": [text(status, body)] });
    assert.equal(send.calls.length, 1, `a ${status} must not be retried`);
    assert.equal(summary.failures[0].message, message);
  }
});

test("Cloudflare's 413 says the file is over 100 MB and how to send it instead", async () => {
  const { send, summary } = await runBatch([fakeFile("long-video.mp4", 140 * MB)], {
    "long-video.mp4": [{ status: 413, contentType: "text/html", body: CLOUDFLARE_413_PAGE }],
  });
  assert.equal(send.calls.length, 1);
  assert.equal(summary.failures[0].message,
    "long-video.mp4 is larger than 100 MB, which is too big to upload over the internet. Upload it from the local network instead, or send a smaller file.");
});

test("a dropped connection on a file over 100 MB is read as Cloudflare's 413, not retried", async () => {
  const { send, summary } = await runBatch([fakeFile("huge.mov", 101 * MB)], { "huge.mov": [NETWORK_ERROR] });
  assert.equal(send.calls.length, 1);
  assert.match(summary.failures[0].message, /^huge\.mov is larger than 100 MB/);
});

test("the shared API error helper recognises Cloudflare's 413 page and JSON errors", async () => {
  const context = uploadContext();
  const response = (status, contentType, body) => ({ status, headers: { get: () => contentType }, text: async () => body });
  assert.match(await context.readAPIErrorMessage(response(413, "text/html", CLOUDFLARE_413_PAGE), "Failed."), /^This file is larger than 100 MB, which is too big to upload over the internet\./);
  // A 413 page that arrives without its status still names the limit.
  assert.match(context.apiErrorMessageFromBody(0, "", CLOUDFLARE_413_PAGE, "Failed."), /^This file is larger than 100 MB/);
  assert.equal(await context.readAPIErrorMessage(response(429, "application/json", '{"error":"too many requests; slow down"}'), "Failed."), "too many requests; slow down");
  assert.equal(await context.readAPIErrorMessage(response(400, "text/plain", "invalid multipart request\n"), "Failed."), "invalid multipart request");
  assert.equal(await context.readAPIErrorMessage(response(502, "text/html", "<html>nginx</html>"), "Failed."), "Failed.");
});

test("a batch carries on past a failed file and sums up every outcome", async () => {
  const { summary, context } = await runBatch([fakeFile("a.png"), fakeFile("b.png"), fakeFile("c.png"), fakeFile("d.png")], {
    "a.png": [created("a.png")],
    "b.png": [duplicate("b.png")],
    "c.png": [text(400, "invalid multipart request\n")],
    "d.png": [created("d.png")],
  });
  assert.equal(context.describeMemeUploadSummary(summary),
    "2 uploaded, 1 duplicate skipped (b.png), 1 failed. c.png could not be uploaded: invalid multipart request.");
});

test("the summary keeps the old wording when everything went in", async () => {
  const context = uploadContext();
  const summary = (createdCount, duplicateNames) => ({
    created: Array.from({ length: createdCount }, () => ({})),
    duplicates: duplicateNames.map((name) => fakeFile(name)),
    failures: [],
    notStarted: [],
  });
  assert.equal(context.describeMemeUploadSummary(summary(1, [])), "Upload complete.");
  assert.equal(context.describeMemeUploadSummary(summary(3, [])), "3 files uploaded.");
  assert.equal(context.describeMemeUploadSummary(summary(0, ["a.png"])), "1 duplicate skipped (a.png).");
  assert.equal(context.describeMemeUploadSummary(summary(2, ["a", "b", "c", "d"])), "2 uploaded, 4 duplicates skipped.");
});

test("a duplicate found by a retry after a lost response counts as uploaded", async () => {
  const { summary } = await runBatch([fakeFile("cat.png"), fakeFile("dog.png")], {
    // The first attempt's bytes all arrived before the connection dropped, so
    // the server most likely saved it.
    "cat.png": [LOST_AFTER_SENT, duplicate("cat.png")],
    // This one dropped mid-upload, so the copy found was already there.
    "dog.png": [NETWORK_ERROR, duplicate("dog.png")],
  });
  assert.deepEqual(plain(summary.created), [{ id: "old-cat.png" }]);
  assert.deepEqual(plain(summary.duplicates.map((file) => file.name)), ["dog.png"]);
});

test("a 401 or 403 stops further files from starting", async () => {
  const names = ["1.png", "2.png", "3.png", "4.png"];
  const { send, summary } = await runBatch(names.map((name) => fakeFile(name)), {
    "1.png": [text(401, "unauthorized")], "2.png": [created("2.png")], "3.png": [created("3.png")], "4.png": [created("4.png")],
  });
  assert.deepEqual(send.calls.map((call) => call.file), ["1.png", "2.png"]);
  assert.equal(summary.authStatus, 401);
  assert.deepEqual(plain(summary.notStarted.map((file) => file.name)), ["1.png", "3.png", "4.png"]);
});

test("progress sums the bytes sent across files and shows Processing after the last byte", async () => {
  const context = uploadContext();
  const file = fakeFile("cat.mp4", 4 * MiB);
  const elements = {
    uploadBusyMessage: { textContent: "" },
    uploadProgressBar: { style: {} },
    uploadProgressTrack: { setAttribute(name, value) { this[name] = value; } },
    uploadProgressPercent: { textContent: "" },
    uploadProgressBytes: { textContent: "" },
    uploadProgressFile: { textContent: "" },
  };
  Object.assign(context, elements);
  const seen = [];
  await context.runMemeUploadBatch([file], {
    send: async (formData, { onProgress, onSent }) => {
      onProgress(1 * MiB, 4 * MiB);
      seen.push([elements.uploadProgressPercent.textContent, elements.uploadProgressBytes.textContent, elements.uploadBusyMessage.textContent]);
      onSent();
      seen.push([elements.uploadProgressPercent.textContent, elements.uploadProgressFile.textContent, elements.uploadBusyMessage.textContent]);
      return created("cat.mp4");
    },
    onChange: context.renderMemeUploadProgress,
  });
  assert.deepEqual(seen, [
    ["25%", "1.0 MB / 4.0 MB", "Uploading..."],
    ["100%", "cat.mp4: processing...", "Processing..."],
  ]);
  assert.equal(elements.uploadProgressBar.style.width, "100%");
  assert.equal(elements.uploadProgressTrack["aria-valuenow"], "100");

  const several = context.memeUploadProgress({
    totalBytes: 300,
    entries: [
      { file: fakeFile("a", 100), phase: "done", sentBytes: 100, outcome: { kind: "created" } },
      { file: fakeFile("b", 100), phase: "uploading", attempt: 2, sentBytes: 50, outcome: null },
      { file: fakeFile("c", 100), phase: "queued", sentBytes: 0, outcome: null },
    ],
  });
  assert.equal(several.percent, 50);
  assert.equal(several.done, 1);
  assert.deepEqual(plain(several.active.map((entry) => context.describeActiveMemeUpload(entry))), ["b (attempt 2 of 3)"]);
});

// FakeXMLHttpRequest plays the browser's XHR for one reply per request, chosen
// by reply(request), firing the upload progress, upload load and load (or
// error) events the real one would.
function fakeXHR(reply) {
  const requests = [];
  class FakeXMLHttpRequest {
    constructor() {
      this.listeners = {};
      this.upload = { listeners: {}, addEventListener: (type, fn) => { (this.upload.listeners[type] ||= []).push(fn); } };
      requests.push(this);
    }
    open(method, url) { this.method = method; this.url = url; }
    addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
    getResponseHeader(name) { return name.toLowerCase() === "content-type" ? this.contentType : null; }
    send(body) {
      this.body = body;
      setImmediate(() => {
        const result = reply(this);
        const fire = (listeners, type, event = {}) => (listeners[type] || []).forEach((fn) => fn(event));
        fire(this.upload.listeners, "progress", { lengthComputable: true, loaded: 10, total: 20 });
        if (result === NETWORK_ERROR) {
          fire(this.listeners, "error");
          return;
        }
        fire(this.upload.listeners, "load");
        Object.assign(this, { status: result.status, contentType: result.contentType, responseText: result.body });
        fire(this.listeners, "load");
      });
    }
  }
  FakeXMLHttpRequest.requests = requests;
  return FakeXMLHttpRequest;
}

test("sendMemeUploadRequest posts to /api/memes and reports progress, the last byte, and the reply", async () => {
  const XMLHttpRequest = fakeXHR(() => created("cat.png"));
  const context = uploadContext({ XMLHttpRequest });
  const events = [];
  const result = await context.sendMemeUploadRequest("body", {
    onProgress: (loaded, total) => events.push(`progress ${loaded}/${total}`),
    onSent: () => events.push("sent"),
  });
  assert.equal(XMLHttpRequest.requests[0].method, "POST");
  assert.equal(XMLHttpRequest.requests[0].url, "/api/memes");
  assert.equal(XMLHttpRequest.requests[0].body, "body");
  assert.deepEqual(events, ["progress 10/20", "sent"]);
  assert.deepEqual(plain(result), plain(created("cat.png")));

  const failed = await uploadContext({ XMLHttpRequest: fakeXHR(() => NETWORK_ERROR) }).sendMemeUploadRequest("body");
  assert.deepEqual(plain(failed), plain(NETWORK_ERROR));
});

// formContext wires submitUploadForm to fake page elements, with files
// selected in the input and tags and notes in the form.
function formContext({ files, XMLHttpRequest, overrides = {} }) {
  const calls = { toasts: [], refreshes: 0, reselected: [], authorized: [], closed: 0, reset: 0 };
  const uploadModal = { classList: classList(), close() { calls.closed += 1; } };
  const uploadBusyOverlay = { classList: classList("hidden"), setAttribute() {} };
  const context = uploadContext({
    XMLHttpRequest,
    uploadModal,
    uploadBusyOverlay,
    uploadBusyMessage: { textContent: "" },
    uploadStatus: { textContent: "" },
    uploadFileInput: { files },
    uploadForm: {
      fields: [["file", files[0]], ["tags", "cats"], ["notes", "hi"]],
      reset() { calls.reset += 1; },
    },
    uploadProgressBar: { style: {} },
    uploadProgressTrack: { setAttribute() {} },
    uploadProgressPercent: { textContent: "" },
    uploadProgressBytes: { textContent: "" },
    uploadProgressFile: { textContent: "" },
    canAdd: () => true,
    syncUploadTagsField() {},
    resetUploadTags() {},
    clearUploadPreview() {},
    setUploadFiles(selected) { calls.reselected.push(Array.from(selected, (file) => file.name)); },
    loadInitialMemes: async () => { calls.refreshes += 1; },
    showToast(message, type) { calls.toasts.push([type, message]); },
    expectAuthorized: async (response) => { calls.authorized.push(response.status); return false; },
    ...overrides,
  });
  const submit = () => context.submitUploadForm({ preventDefault() {} });
  const busy = () => uploadModal.classList.contains("is-busy") || !uploadBusyOverlay.classList.contains("hidden");
  return { context, calls, submit, busy };
}

test("a successful upload closes the dialog without waiting for the grid to reload", async () => {
  const files = [fakeFile("a.png"), fakeFile("b.png")];
  const XMLHttpRequest = fakeXHR((request) => created(request.body.entries.find(([name]) => name === "file")[1].name));
  const { context, calls, submit, busy } = formContext({
    files, XMLHttpRequest, overrides: { loadInitialMemes: () => { calls.refreshes += 1; return new Promise(() => {}); } },
  });
  await submit();
  assert.equal(busy(), false);
  assert.equal(calls.closed, 1);
  assert.equal(calls.refreshes, 1);
  assert.equal(calls.reset, 1);
  assert.deepEqual(calls.toasts, [["success", "2 files uploaded."]]);
  assert.equal(context.uploadStatus.textContent, "2 files uploaded.");
  // Each request repeated the form's tags and notes and carried one file,
  // not the whole selection the form holds.
  for (const request of XMLHttpRequest.requests) {
    const entries = request.body.entries;
    assert.deepEqual(entries.slice(0, 2), [["tags", "cats"], ["notes", "hi"]]);
    assert.equal(entries.filter(([name]) => name === "file").length, 1);
  }
});

test("the dialog never stays stuck uploading", async (t) => {
  await t.test("when every attempt fails", async () => {
    const { context, calls, submit, busy } = formContext({ files: [fakeFile("cat.png")], XMLHttpRequest: fakeXHR(() => NETWORK_ERROR) });
    await submit();
    assert.equal(busy(), false);
    assert.equal(calls.closed, 0);
    assert.match(context.uploadStatus.textContent, /^1 failed\. cat\.png could not be uploaded because the connection failed/);
    assert.deepEqual(calls.reselected, [["cat.png"]]);
    assert.equal(calls.toasts[0][0], "error");
  });

  await t.test("when the request cannot even be made", async () => {
    const XMLHttpRequest = function () { throw new Error("XMLHttpRequest is broken"); };
    const { context, submit, busy } = formContext({ files: [fakeFile("cat.png")], XMLHttpRequest });
    await submit();
    assert.equal(busy(), false);
    assert.match(context.uploadStatus.textContent, /cat\.png could not be uploaded\./);
  });

  await t.test("when reporting the result throws", async () => {
    const { context, submit, busy } = formContext({
      files: [fakeFile("cat.png")],
      XMLHttpRequest: fakeXHR(() => created("cat.png")),
      overrides: { showToast() { throw new Error("toast region missing"); } },
    });
    await submit();
    assert.equal(busy(), false);
    assert.match(context.uploadStatus.textContent, /Something went wrong while uploading/);
  });

  await t.test("when the session has ended", async () => {
    const { calls, submit, busy } = formContext({ files: [fakeFile("cat.png")], XMLHttpRequest: fakeXHR(() => text(401, "unauthorized")) });
    await submit();
    assert.equal(busy(), false);
    assert.deepEqual(calls.authorized, [401]);
  });

  await t.test("and a second submit while one runs is ignored", async () => {
    const XMLHttpRequest = fakeXHR(() => created("cat.png"));
    const { submit, busy } = formContext({ files: [fakeFile("cat.png")], XMLHttpRequest });
    const first = submit();
    assert.equal(busy(), true);
    await submit();
    await first;
    assert.equal(XMLHttpRequest.requests.length, 1);
    assert.equal(busy(), false);
  });
});
