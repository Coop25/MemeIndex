// Run with: node --test scripts/media-loading.test.cjs
// What the page downloads, and when: the Home spotlight, the Home rows, the
// grid's video posters and the meme modal. The server sends every byte over
// its home uplink, so nothing big should load before the visitor asks for it,
// and nothing should keep loading after they have moved on.
const assert = require("node:assert/strict");
const { test } = require("node:test");
const vm = require("node:vm");
const { readAppSource, extractAll } = require("./app-source.cjs");

const source = readAppSource();

class FakeClassList {
  constructor() { this.names = new Set(); }
  add(...names) { names.forEach((name) => this.names.add(name)); }
  remove(...names) { names.forEach((name) => this.names.delete(name)); }
  contains(name) { return this.names.has(name); }
  toggle(name, force) {
    const on = force === undefined ? !this.names.has(name) : !!force;
    if (on) this.names.add(name); else this.names.delete(name);
    return on;
  }
}

class FakeStyle {
  constructor() { this.props = {}; }
  setProperty(name, value) { this.props[name] = String(value); }
  removeProperty(name) { delete this.props[name]; }
  get width() { return this.props.width || ""; }
  set width(value) { this.props.width = value; }
  get height() { return this.props.height || ""; }
  set height(value) { this.props.height = value; }
}

class FakeNode {
  constructor(tagName = "div") {
    this.tagName = tagName.toUpperCase();
    this.classList = new FakeClassList();
    this.attributes = new Map();
    this.listeners = {};
    this.children = [];
    this.parentElement = null;
    this.style = new FakeStyle();
    this.dataset = {};
    this.hidden = false;
  }
  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.has(name) ? this.attributes.get(name) : null; }
  hasAttribute(name) { return this.attributes.has(name); }
  removeAttribute(name) { this.attributes.delete(name); }
  addEventListener(type, handler, options = {}) {
    (this.listeners[type] ||= []).push({ handler, once: !!options?.once });
  }
  dispatch(type) {
    const listeners = this.listeners[type] || [];
    this.listeners[type] = listeners.filter((listener) => !listener.once);
    listeners.forEach((listener) => listener.handler({ type, target: this }));
  }
  appendChild(node) {
    node.parentElement = this;
    this.children.push(node);
    return node;
  }
  replaceChildren(...nodes) {
    this.children.forEach((child) => { child.parentElement = null; });
    this.children = [];
    nodes.forEach((node) => this.appendChild(node));
  }
  get firstElementChild() { return this.children[0] || null; }
  set innerHTML(value) { if (value === "") this.replaceChildren(); }
  contains(node) {
    for (let current = node; current; current = current.parentElement) {
      if (current === this) return true;
    }
    return false;
  }
  // Matches tag names only ("video, audio"), which is all the code under test asks.
  querySelectorAll(selector) {
    const tags = selector.split(",").map((part) => part.trim().toUpperCase());
    const found = [];
    const walk = (node) => node.children.forEach((child) => {
      if (tags.includes(child.tagName)) found.push(child);
      walk(child);
    });
    walk(this);
    return found;
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
}

// srcLog records each src assignment with the settings in place at that
// moment, because those are what the browser's load reads.
class FakeImage extends FakeNode {
  constructor() {
    super("img");
    this.loading = "eager";
    this.decoding = "auto";
    this.complete = false;
    this.naturalWidth = 0;
    this.naturalHeight = 0;
    this.srcLog = [];
    FakeImage.created.push(this);
  }
  get src() { return this.getAttribute("src") || ""; }
  set src(value) {
    this.setAttribute("src", value);
    this.srcLog.push({ src: value, loading: this.loading });
  }
}
FakeImage.created = [];

class FakeMedia extends FakeNode {
  constructor(tagName) {
    super(tagName);
    this.paused = true;
    this.muted = false;
    this.volume = 1;
    this.loop = false;
    this.preload = "auto";
    this.poster = "";
    this.playCalls = 0;
    this.loadCalls = 0;
    this.srcLog = [];
  }
  get src() { return this.getAttribute("src") || ""; }
  set src(value) {
    this.setAttribute("src", value);
    this.srcLog.push({ src: value, preload: this.preload, poster: this.poster });
  }
  play() {
    this.playCalls += 1;
    this.paused = false;
    this.dispatch("play");
    return Promise.resolve();
  }
  pause() { this.paused = true; }
  load() { this.loadCalls += 1; }
}
class FakeVideo extends FakeMedia { constructor() { super("video"); } }
class FakeAudio extends FakeMedia { constructor() { super("audio"); } }

function fakeDocument() {
  return {
    body: { classList: new FakeClassList() },
    createElement(tagName) {
      if (tagName === "img") return new FakeImage();
      if (tagName === "video") return new FakeVideo();
      if (tagName === "audio") return new FakeAudio();
      return new FakeNode(tagName);
    },
  };
}

function domGlobals() {
  return {
    console,
    document: fakeDocument(),
    Image: FakeImage,
    HTMLImageElement: FakeImage,
    HTMLMediaElement: FakeMedia,
    HTMLVideoElement: FakeVideo,
    HTMLAudioElement: FakeAudio,
  };
}

// ---- Home spotlight -------------------------------------------------------

const spotlightSource = extractAll(source, [
  "SPOTLIGHT_HISTORY_LIMIT", "spotlight", "spotlightControlsObserver", "previewRatioCache",
  "isImageMeme", "isVideoMeme", "isMP3Meme", "getMemeById",
  "spotlightAutoplayOn", "spotlightLoopOn", "noteSpotlightInteraction", "spotlightOnShow",
  "currentSpotlightMeme", "upcomingSpotlightItems", "advanceSpotlight", "showNextSpotlight",
  "showPreviousSpotlight", "spotlightKindLabel", "spotlightMediaElements", "pauseSpotlightMedia",
  "retireSpotlightMedia", "syncSpotlightWithPage", "prepareSpotlightMedia", "renderSpotlight",
  "openSpotlightMeme", "showSpotlightOriginal",
]);

const video = (id) => ({ id, contentType: "video/mp4", originalName: `${id}.mp4`, filePath: `/uploads/${id}.mp4`, previewPath: `/thumbnails/${id}.jpg` });
const image = (id) => ({ id, contentType: "image/png", originalName: `${id}.png`, filePath: `/uploads/${id}.png`, previewPath: `/thumbnails/${id}.jpg` });

function spotlightContext({ items, autoplay = true } = {}) {
  const globals = domGlobals();
  globals.document.body.classList.add("home-mode");
  const context = vm.createContext({
    ...globals,
    homeSpotlight: new FakeNode("article"),
    homeSpotlightStage: new FakeNode("div"),
    homeSpotlightBackdrop: new FakeImage(),
    homeSpotlightAutoplay: { checked: autoplay },
    homeSpotlightLoop: { checked: true },
  });
  vm.runInContext(`
    var state = { memes: [] };
    var opened = [];
    function openModal(id) { opened.push(id); }
    function buildPreview() { return document.createElement("div"); }
    function buildSpotlightControls() { return document.createElement("div"); }
    function renderSpotlightDetails() {}
    function renderSpotlightQueue() {}
    async function topUpSpotlightQueue() {}
    function applyDefaultMediaVolume() {}
    function syncStoredMediaVolumeFromElement() {}
  `, context);
  vm.runInContext(spotlightSource, context);
  context.items = items;
  vm.runInContext("spotlight.history = items.slice(0, 1); spotlight.pos = 0; spotlight.queue = items.slice(1);", context);
  return context;
}

const stageMedia = (context) => context.homeSpotlightStage.firstElementChild;
const run = (context, code) => vm.runInContext(code, context);

test("the first spotlight render shows a video's poster, downloads nothing and does not play", () => {
  const context = spotlightContext({ items: [video("a"), video("b")] });
  run(context, "renderSpotlight()");
  const player = stageMedia(context);
  assert.ok(player instanceof FakeVideo);
  assert.deepEqual(player.srcLog, [{ src: "/uploads/a.mp4", preload: "none", poster: "/thumbnails/a.jpg" }]);
  assert.equal(player.playCalls, 0, "Autoplay is on, but nothing plays before the visitor uses the spotlight");
  assert.equal(context.homeSpotlightBackdrop.src, "/thumbnails/a.jpg");
});

test("the first play press is the visitor's; after it Autoplay governs the next items", () => {
  const context = spotlightContext({ items: [video("a"), video("b"), video("c")] });
  run(context, "renderSpotlight()");
  stageMedia(context).play();
  run(context, "showNextSpotlight()");
  const next = stageMedia(context);
  assert.equal(next.src, "/uploads/b.mp4");
  assert.equal(next.srcLog[0].preload, "metadata");
  assert.equal(next.playCalls, 1);

  context.homeSpotlightAutoplay.checked = false;
  run(context, "showNextSpotlight()");
  assert.equal(stageMedia(context).src, "/uploads/c.mp4");
  assert.equal(stageMedia(context).playCalls, 0, "Autoplay off leaves the item paused");
});

test("Next and Previous count as using the spotlight", () => {
  for (const action of ["showNextSpotlight()", "showPreviousSpotlight(); renderSpotlight()"]) {
    const context = spotlightContext({ items: [video("a"), video("b")] });
    run(context, "renderSpotlight()");
    run(context, action);
    assert.equal(stageMedia(context).playCalls, 1, action);
  }
});

test("an image shows its thumbnail and loads the original only when it is opened", () => {
  const context = spotlightContext({ items: [image("a")] });
  run(context, "state.memes = items; renderSpotlight()");
  const picture = stageMedia(context);
  assert.ok(picture instanceof FakeImage);
  assert.equal(picture.src, "/thumbnails/a.jpg");
  assert.equal(context.homeSpotlightBackdrop.src, "/thumbnails/a.jpg");

  run(context, "openSpotlightMeme()");
  assert.equal(picture.src, "/uploads/a.png");
  assert.deepEqual([...run(context, "opened")], ["a"]);
});

test("a video's stage takes its shape from the poster before any metadata", () => {
  const context = spotlightContext({ items: [video("a")] });
  FakeImage.created = [];
  run(context, "renderSpotlight()");
  const poster = FakeImage.created.find((picture) => picture.src === "/thumbnails/a.jpg" && picture !== context.homeSpotlightBackdrop);
  assert.ok(poster, "the poster is measured");
  poster.naturalWidth = 640;
  poster.naturalHeight = 1138;
  poster.dispatch("load");
  assert.equal(context.homeSpotlightStage.style.props["--spot-ratio"], (640 / 1138).toFixed(4));
});

test("leaving Home drops the spotlight's download, and coming back puts it back paused", () => {
  const context = spotlightContext({ items: [video("a"), video("b")] });
  const body = context.document.body.classList;
  run(context, "renderSpotlight()");
  stageMedia(context).play();
  const playing = stageMedia(context);

  body.remove("home-mode");
  run(context, "syncSpotlightWithPage()");
  assert.equal(playing.paused, true);
  assert.equal(playing.getAttribute("src"), null, "the source is dropped, not just paused");
  assert.equal(playing.loadCalls, 1);
  run(context, "syncSpotlightWithPage()");
  assert.equal(playing.loadCalls, 1, "an already released player is left alone");

  body.add("home-mode");
  run(context, "syncSpotlightWithPage()");
  const restored = stageMedia(context);
  assert.notEqual(restored, playing);
  assert.equal(restored.src, "/uploads/a.mp4");
  assert.equal(restored.srcLog[0].preload, "none");
  assert.equal(restored.playCalls, 0);
});

test("the reel opening over Home releases the spotlight too", () => {
  const context = spotlightContext({ items: [video("a")] });
  const body = context.document.body.classList;
  run(context, "renderSpotlight()");
  const player = stageMedia(context);
  body.add("random-reel-open");
  run(context, "syncSpotlightWithPage()");
  assert.equal(player.getAttribute("src"), null);

  body.remove("random-reel-open");
  run(context, "syncSpotlightWithPage()");
  assert.equal(stageMedia(context).src, "/uploads/a.mp4");
  assert.equal(stageMedia(context).playCalls, 0);
});

// ---- Home rows --------------------------------------------------------------

const rowSource = extractAll(source, [
  "PREVIEW_RATIO_MIN", "PREVIEW_RATIO_MAX", "DASHBOARD_RECENT_MOBILE_COUNT", "dashboardRecentLayoutFrame",
  "pickJustifiedRow", "dashboardRowCandidateCount", "loadDashboardPreviews", "layoutDashboardRow",
  "renderDashboardMemeCollection",
]);

// A deterministic stream of numbers in [0, 1).
function random(seed) {
  let value = seed;
  return () => {
    value = (value * 1103515245 + 12345) % 2147483648;
    return value / 2147483648;
  };
}

class FakeRow extends FakeNode {
  constructor(width) {
    super("div");
    this.clientWidth = width;
  }
  querySelectorAll(selector) {
    return selector === ".meme-card" ? this.children : super.querySelectorAll(selector);
  }
}

function rowCard(ratio) {
  const card = new FakeNode("article");
  const preview = new FakeImage();
  preview.loading = "lazy";
  card._previewFrame = { firstElementChild: preview };
  card._previewRatio = ratio;
  return card;
}

function rowContext({ phone = false, innerWidth = 1800 } = {}) {
  const context = vm.createContext({
    ...domGlobals(),
    window: { innerWidth, matchMedia: () => ({ matches: phone }) },
    getComputedStyle: (element) => (element instanceof FakeRow
      ? { columnGap: "14px" }
      : { borderLeftWidth: "1px", borderRightWidth: "1px" }),
    dashboardFavorites: null,
    dashboardRows: [],
    requestAnimationFrame: () => 1,
  });
  vm.runInContext(rowSource, context);
  return context;
}

test("a row's layout never looks past its candidate count, whatever the later shapes", () => {
  const context = rowContext();
  const next = random(7);
  for (let round = 0; round < 400; round += 1) {
    const width = 300 + next() * 3500;
    const gap = 4 + next() * 20;
    const target = 150 + next() * 150;
    const ratios = Array.from({ length: 24 }, () => 0.5 + next() * 1.7);
    const count = context.dashboardRowCandidateCount(width, gap, target);
    const expected = context.pickJustifiedRow(ratios, width, gap, target, target * 1.5);
    assert.ok(expected.count <= count, `shows ${expected.count} of ${count} candidates`);
    for (const later of [0.5, 2.2]) {
      const changed = ratios.map((ratio, index) => (index < count ? ratio : later));
      assert.deepEqual({ ...context.pickJustifiedRow(changed, width, gap, target, target * 1.5) }, { ...expected });
    }
  }
});

test("desktop rows load only the previews the layout can use; the rest stay lazy and hidden", () => {
  const context = rowContext();
  const row = new FakeRow(1500);
  const next = random(3);
  row.replaceChildren(...Array.from({ length: 24 }, () => rowCard(0.5625 + next())));
  context.layoutDashboardRow(row);

  const cards = row.children;
  const eager = cards.filter((card) => card._previewFrame.firstElementChild.loading === "eager").length;
  assert.ok(eager > 0 && eager < 16, `${eager} of 24 previews load`);
  cards.forEach((card, index) => {
    const loading = card._previewFrame.firstElementChild.loading;
    assert.equal(loading, index < eager ? "eager" : "lazy", `card ${index}`);
    if (!card.hidden) assert.equal(loading, "eager", `shown card ${index} loads`);
  });
  assert.ok(cards.slice(eager).every((card) => card.hidden), "unloaded cards are hidden");
});

test("phone rows load only the six cards they show", () => {
  const context = rowContext({ phone: true });
  const row = new FakeRow(390);
  row.replaceChildren(...Array.from({ length: 24 }, () => rowCard(1)));
  context.layoutDashboardRow(row);
  row.children.forEach((card, index) => {
    assert.equal(card.hidden, index >= 6, `card ${index} hidden`);
    assert.equal(card._previewFrame.firstElementChild.loading, index < 6 ? "eager" : "lazy", `card ${index}`);
  });
});

test("rendering a Home row hides and loads its cards at once, before any frame", () => {
  const context = rowContext();
  const row = new FakeRow(1500);
  context.dashboardRows.push(row);
  const next = random(11);
  vm.runInContext(`
    function upsertMemeInState() {}
    function layoutCardTags() {}
  `, context);
  context.buildMemeCardElement = () => rowCard(0.5625 + next());
  context.renderDashboardMemeCollection(row, Array.from({ length: 24 }, (_, index) => ({ id: `m${index}`, originalName: "" })), "");
  const loaded = row.children.filter((card) => card._previewFrame.firstElementChild.loading === "eager").length;
  assert.ok(loaded > 0 && loaded < 16, `${loaded} of 24 previews load`);
  assert.ok(row.children.some((card) => card.hidden), "the cards past the row are hidden already");
});

// ---- Grid cards -------------------------------------------------------------

test("grid video posters load lazily and decode off the main thread", () => {
  const context = vm.createContext(domGlobals());
  vm.runInContext(extractAll(source, ["escapeHTML", "pickIcon", "buildPreview"]), context);
  const poster = context.buildPreview(video("a"));
  assert.ok(poster instanceof FakeImage);
  assert.equal(poster.loading, "lazy");
  assert.equal(poster.decoding, "async");
  assert.equal(poster.srcLog[0].loading, "lazy", "lazy is set before the source");
});

test("a grid card builds its preview once", () => {
  const parts = {
    ".meme-card": new FakeNode("article"),
    ".card-hitarea": new FakeNode("button"),
    ".preview-frame": new FakeNode("div"),
    ".favorite-button": new FakeNode("button"),
    ".tag-list": new FakeNode("div"),
    ".card-copy-link": new FakeNode("button"),
  };
  const context = vm.createContext({
    ...domGlobals(),
    cardTemplate: { content: { cloneNode: () => ({ querySelector: (selector) => parts[selector] }) } },
  });
  vm.runInContext(`
    var built = 0;
    function buildPreview() { built += 1; return document.createElement("img"); }
    function applyFavoriteStateToButton() {}
    function canView() { return true; }
    function fitCardToPreviewRatio() {}
  `, context);
  vm.runInContext(extractAll(source, ["previewKindForMeme", "updateMemeCardElement", "buildMemeCardElement"]), context);
  const card = context.buildMemeCardElement(video("a"));
  assert.equal(card, parts[".meme-card"]);
  assert.equal(vm.runInContext("built", context), 1);
  assert.equal(parts[".preview-frame"].children.length, 1);
  assert.equal(parts[".preview-frame"].firstElementChild.dataset.previewSrc, "/thumbnails/a.jpg");
});

// ---- Meme modal -------------------------------------------------------------

function modalContext() {
  const context = vm.createContext({
    ...domGlobals(),
    modalPreview: new FakeNode("div"),
    memeModal: { open: true, classList: new FakeClassList(), close() { this.open = false; } },
    overlayClose: { classList: new FakeClassList() },
    modalPanelToggle: null,
  });
  vm.runInContext(`
    var activeMemeId = "a";
    var modalSnapshot = null;
    var adminTagReviewSessionActive = false;
    function applyDefaultMediaVolume() {}
    function syncStoredMediaVolumeFromElement() {}
    function clearMemeModalUIHideTimer() {}
    function hasUnsavedModalChanges() { return false; }
    function setModalAuditVisibility() {}
    function resumeAudiobookAfterMemeModal() {}
    function clearMemeDeepLinkURL() {}
    function unwindModalHistoryState() {}
  `, context);
  vm.runInContext(extractAll(source, ["escapeHTML", "pickIcon", "buildModalPreview", "releaseModalPreview", "closeModal"]), context);
  return context;
}

test("the modal shows an image's thumbnail first and swaps in the original once it is up", () => {
  const context = modalContext();
  const picture = context.buildModalPreview(image("a"));
  assert.equal(picture.src, "/thumbnails/a.jpg");
  assert.equal(picture.style.width, "100%", "the thumbnail fills the frame as the original will");

  picture.dispatch("load");
  assert.equal(picture.src, "/uploads/a.png");
  assert.equal(picture.style.width, "100%", "kept until the original has loaded");
  picture.dispatch("load");
  assert.equal(picture.src, "/uploads/a.png");
  assert.equal(picture.style.width, "", "the original keeps its own size rules");
});

test("an image that is its own preview loads once", () => {
  const context = modalContext();
  const picture = context.buildModalPreview({ ...image("a"), previewPath: "/uploads/a.png" });
  picture.dispatch("load");
  assert.deepEqual(picture.srcLog.map((entry) => entry.src), ["/uploads/a.png"]);
});

test("a modal video shows the thumbnail as its poster", () => {
  const context = modalContext();
  const player = context.buildModalPreview(video("a"));
  assert.equal(player.srcLog[0].poster, "/thumbnails/a.jpg");
});

test("closing the modal releases its media instead of only pausing it", () => {
  const context = modalContext();
  const player = context.buildModalPreview(video("a"));
  context.modalPreview.appendChild(player);
  player.play();
  assert.equal(context.closeModal(), true);
  assert.equal(player.paused, true);
  assert.equal(player.getAttribute("src"), null, "the source is dropped so the download stops");
  assert.equal(player.loadCalls, 1);
  assert.equal(context.memeModal.open, false);
});

test("closing the modal cancels an image original still on its way", () => {
  const context = modalContext();
  const picture = context.buildModalPreview(image("a"));
  context.modalPreview.appendChild(picture);
  picture.dispatch("load");
  context.closeModal();
  assert.equal(picture.getAttribute("src"), null);
});
