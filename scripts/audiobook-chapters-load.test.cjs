// Run with: node --test scripts/audiobook-chapters-load.test.cjs
//
// The audiobook list no longer carries chapters (they were most of its
// bytes), only chapter_count. These pin how the player gets them instead:
// it fetches the book's own record when it opens, fills the chapters in when
// they land, and never shows a stale book's chapters or an empty list meanwhile.
const assert = require("node:assert/strict");
const { test } = require("node:test");
const vm = require("node:vm");
const { readAppSource, extractAll, extractFunction } = require("./app-source.cjs");

const source = readAppSource();
const chaptersSource = extractAll(source, [
  "audiobookChaptersNotLoaded", "loadAudiobookPlayerChapters", "normalizeAudiobookChapters", "renderAudiobookPlayerMeta",
]);

const CHAPTERS = [
  { title: "Two", start_seconds: 600, end_seconds: 0 },
  { title: "One", start_seconds: 0, end_seconds: 600 },
];

function createHarness() {
  const context = vm.createContext({ console });
  vm.runInContext(`
    var state = { audiobooks: { player: null } };
    var requests = [];
    var calls = { rendered: [], mediaSession: [], progress: 0 };
    var audiobookPlayerMeta = { innerHTML: "" };
    function fetchAudiobookJSON(url) { return new Promise((resolve) => requests.push({ url, resolve })); }
    function renderAudiobookPlayerChapters(chapters) { calls.rendered.push(chapters); }
    function updateAudiobookMediaSessionChapterHandlers(hasChapters) { calls.mediaSession.push(hasChapters); }
    function updateAudiobookPlayerProgressUI() { calls.progress += 1; }
    function audiobookDisplayTitle(item) { return item.title || ""; }
    function formatSize(bytes) { return bytes + " B"; }
    function formatMediaTime(seconds) { return seconds + "s"; }
    function escapeHTML(text) { return String(text); }
  `, context);
  vm.runInContext(chaptersSource, context);
  const run = (code) => vm.runInContext(code, context);
  return {
    run,
    open: (id) => run(`state.audiobooks.player = { id: ${JSON.stringify(id)}, chapters: [], durationSeconds: 1800, bookmarks: [] }`),
    load: () => run("loadAudiobookPlayerChapters(state.audiobooks.player)"),
    answer: (index, record) => run(`requests[${index}]`).resolve(record),
  };
}

test("a list entry with chapters fetches them; a full record or a chapterless book does not", () => {
  const h = createHarness();
  assert.equal(h.run('audiobookChaptersNotLoaded({ id: "b", chapter_count: 12 })'), true);
  assert.equal(h.run('audiobookChaptersNotLoaded({ id: "b", chapter_count: 0 })'), false);
  assert.equal(h.run('audiobookChaptersNotLoaded({ id: "b", chapter_count: 2, chapters: [{}, {}] })'), false);
  assert.equal(h.run('audiobookChaptersNotLoaded({ id: "b" })'), true, "unknown count: ask rather than guess none");
});

test("chapters fill in when the book's record lands, in playback order", async () => {
  const h = createHarness();
  h.open("book-1");
  const done = h.load();
  assert.equal(h.run("requests[0].url"), "/api/audiobooks/book-1");
  assert.equal(h.run("calls.rendered.length"), 0, "nothing drawn while the request is in flight");
  assert.equal(h.run("state.audiobooks.player.chapters.length"), 0);

  h.answer(0, { id: "book-1", duration_seconds: 1800, chapter_count: 2, chapters: CHAPTERS });
  await done;
  const chapters = JSON.parse(h.run("JSON.stringify(state.audiobooks.player.chapters)"));
  assert.deepEqual(chapters.map((c) => [c.title, c.start_seconds, c.end_seconds]), [["One", 0, 600], ["Two", 600, 1800]]);
  assert.equal(h.run("calls.rendered.length"), 1);
  assert.equal(h.run("calls.rendered[0] === state.audiobooks.player.chapters"), true);
  assert.equal(h.run("JSON.stringify(calls.mediaSession)"), "[true]");
  assert.equal(h.run("calls.progress"), 1, "seek bar and chapter label switch to chapter-relative");
});

test("a reply for a book the player has moved on from is dropped", async () => {
  const h = createHarness();
  h.open("book-1");
  const first = h.load();
  h.open("book-2");
  h.answer(0, { id: "book-1", duration_seconds: 1800, chapters: CHAPTERS });
  await first;
  assert.equal(h.run("state.audiobooks.player.id"), "book-2");
  assert.equal(h.run("state.audiobooks.player.chapters.length"), 0);
  assert.equal(h.run("calls.rendered.length"), 0);
});

test("a reply for the same book opened again is left to the newer request", async () => {
  const h = createHarness();
  h.open("book-1");
  const stale = h.load();
  h.open("book-1");
  h.answer(0, { id: "book-1", duration_seconds: 1800, chapters: CHAPTERS });
  await stale;
  assert.equal(h.run("calls.rendered.length"), 0, "the reopened player is a new player; the old reply is not applied to it");
});

test("a closed player or a failed request leaves the book without chapters", async () => {
  const h = createHarness();
  h.open("book-1");
  const closed = h.load();
  h.run("state.audiobooks.player = null");
  h.answer(0, { id: "book-1", chapters: CHAPTERS });
  await closed;
  assert.equal(h.run("calls.rendered.length"), 0);

  h.open("book-1");
  const failed = h.load();
  h.answer(1, null);
  await failed;
  assert.equal(h.run("state.audiobooks.player.chapters.length"), 0);
  assert.equal(h.run("calls.rendered.length"), 0);
});

test("the details panel shows the chapter count from a list entry", () => {
  const h = createHarness();
  h.run('renderAudiobookPlayerMeta({ title: "Book", chapter_count: 14, duration_seconds: 60 })');
  assert.match(h.run("audiobookPlayerMeta.innerHTML"), /<dt>Chapters<\/dt><dd>14<\/dd>/);
  h.run('renderAudiobookPlayerMeta({ title: "Book", chapters: [{}, {}, {}], chapter_count: 3 })');
  assert.match(h.run("audiobookPlayerMeta.innerHTML"), /<dt>Chapters<\/dt><dd>3<\/dd>/);
  h.run('renderAudiobookPlayerMeta({ title: "Book", chapter_count: 0 })');
  assert.doesNotMatch(h.run("audiobookPlayerMeta.innerHTML"), /Chapters/);
});

test("opening the player starts the chapter fetch only when the entry lacks them", () => {
  const open = extractFunction(source, "openAudiobookPlayer");
  assert.match(open, /if \(audiobookChaptersNotLoaded\(item\)\) \{\s*loadAudiobookPlayerChapters\(state\.audiobooks\.player\)/);
  // The fetch must not gate playback: nothing in the open flow awaits it.
  assert.doesNotMatch(open, /await\s+loadAudiobookPlayerChapters/);
});
