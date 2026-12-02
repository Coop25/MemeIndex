// Uploading files and importing media links, with their tag editors.

let uploadTagSuggestionAbortController = null;
let linkUploadTagSuggestionAbortController = null;
let uploadPreviewURL = null;

function clearUploadPreview() {
  if (uploadPreviewURL) {
    URL.revokeObjectURL(uploadPreviewURL);
    uploadPreviewURL = null;
  }
  uploadPreview.innerHTML = `
    <div class="file-icon upload-empty-preview">
      <span class="upload-empty-icon" aria-hidden="true">
        <svg viewBox="0 0 24 24"><path d="M12 15V4m0 0L8 8m4-4 4 4M5 14v4a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2v-4"/></svg>
      </span>
      <strong>Drop files to preview</strong>
      <span>Review your selection before it enters the vault.</span>
    </div>`;
}

function setUploadDragActive(active) {
  uploadPreviewWrap?.classList.toggle("is-drag-active", active);
}

function setUploadFiles(files) {
  if (!uploadFileInput) return;
  if (!files || files.length === 0) {
    uploadFileInput.value = "";
    renderUploadPreview(null, 0);
    return;
  }

  try {
    const dataTransfer = new DataTransfer();
    for (const file of files) {
      dataTransfer.items.add(file);
    }
    uploadFileInput.files = dataTransfer.files;
  } catch (error) {
    console.warn("Could not assign dropped files to upload input", error);
  }

  renderUploadPreview(files[0], files.length);
}

function renderUploadPreview(file, totalFiles = 1) {
  clearUploadPreview();
  if (!file) {
    return;
  }

  uploadPreview.innerHTML = "";

  uploadPreviewURL = URL.createObjectURL(file);
  const type = file.type || "";
  const fileName = file.name || "Selected file";
  const appendSelectionCount = () => {
    if (totalFiles <= 1) {
      return;
    }
    const extra = document.createElement("div");
    extra.className = "upload-preview-count";
    extra.textContent = `+${totalFiles - 1} more selected`;
    uploadPreview.appendChild(extra);
  };

  if (type.startsWith("image/")) {
    const img = document.createElement("img");
    img.src = uploadPreviewURL;
    img.alt = fileName;
    uploadPreview.appendChild(img);
    appendSelectionCount();
    return;
  }

  if (type.startsWith("video/")) {
    const video = document.createElement("video");
    video.src = uploadPreviewURL;
    video.controls = true;
    video.preload = "metadata";
    applyDefaultMediaVolume(video);
    uploadPreview.appendChild(video);
    appendSelectionCount();
    return;
  }

  if (type.startsWith("audio/") || fileName.toLowerCase().endsWith(".mp3")) {
    const audio = document.createElement("audio");
    audio.src = uploadPreviewURL;
    audio.controls = true;
    audio.preload = "metadata";
    applyDefaultMediaVolume(audio);
    uploadPreview.appendChild(audio);
    appendSelectionCount();
    return;
  }

  const icon = document.createElement("div");
  icon.className = "file-icon";
  icon.innerHTML = `<strong>${pickIcon(type || fileName)}</strong><span>${escapeHTML(fileName)}</span><span>Preview availability depends on the file type.</span>`;
  uploadPreview.appendChild(icon);
  appendSelectionCount();
}

function syncUploadTagsField() {
  uploadTagsHidden.value = uploadTagState.map((tag) => tag.value).join(", ");
}

function resetUploadTags() {
  uploadTagState = [];
  uploadSuggestionState = [];
  activeUploadSuggestionIndex = -1;
  if (uploadTagSuggestionAbortController) {
    uploadTagSuggestionAbortController.abort();
    uploadTagSuggestionAbortController = null;
  }
  uploadTagsInput.value = "";
  syncUploadTagsField();
  renderUploadTagEditor();
  renderUploadTagSuggestions();
}

function getUploadTagValues() {
  return uploadTagState.map((tag) => tag.value);
}

function addUploadTag(rawTag) {
  const tag = normalizeTagValue(rawTag);
  if (!tag || uploadTagState.some((entry) => entry.value === tag)) return;
  uploadTagState = [...uploadTagState, createModalTag(tag)];
  uploadTagsInput.value = "";
  uploadSuggestionState = [];
  activeUploadSuggestionIndex = -1;
  syncUploadTagsField();
  renderUploadTagEditor();
  renderUploadTagSuggestions();
}

function removeUploadTag(tagIdToRemove) {
  uploadTagState = uploadTagState.filter((tag) => tag.id !== tagIdToRemove);
  if (!normalizeTagValue(uploadTagsInput.value)) {
    uploadSuggestionState = [];
  }
  syncUploadTagsField();
  renderUploadTagEditor();
  renderUploadTagSuggestions();
}

function renderUploadTagEditor() {
  uploadTagChips.innerHTML = "";
  for (const tag of uploadTagState) {
    const chip = document.createElement("span");
    chip.className = "tag-token";

    const label = document.createElement("span");
    label.className = "tag-token-label";
    label.textContent = tag.value;

    const removeButton = document.createElement("button");
    removeButton.type = "button";
    removeButton.className = "tag-token-remove";
    removeButton.setAttribute("aria-label", `Remove ${tag.value}`);
    removeButton.textContent = "×";
    removeButton.addEventListener("click", (event) => {
      event.preventDefault();
      event.stopPropagation();
      removeUploadTag(tag.id);
      uploadTagsInput.focus();
    });

    chip.append(label, removeButton);
    uploadTagChips.appendChild(chip);
  }
}

function renderUploadTagSuggestions() {
  renderTagSuggestionList(uploadTagsInput, uploadTagSuggestions, uploadSuggestionState, activeUploadSuggestionIndex,
    (index) => { activeUploadSuggestionIndex = index; }, addUploadTag);
}

async function fetchUploadTagSuggestions() {
  if (!canAdd()) return;
  const needle = normalizeTagValue(uploadTagsInput.value);
  if (!needle) {
    if (uploadTagSuggestionAbortController) {
      uploadTagSuggestionAbortController.abort();
      uploadTagSuggestionAbortController = null;
    }
    uploadSuggestionState = [];
    renderUploadTagSuggestions();
    return;
  }

  if (uploadTagSuggestionAbortController) {
    uploadTagSuggestionAbortController.abort();
  }

  uploadTagSuggestionAbortController = new AbortController();

  try {
    const response = await fetch(`/api/tags?q=${encodeURIComponent(needle)}`, {
      signal: uploadTagSuggestionAbortController.signal,
    });
    if (!response.ok) {
      return;
    }

    const payload = await response.json();
    if (normalizeTagValue(uploadTagsInput.value) !== needle) {
      return;
    }
    uploadSuggestionState = (payload.tags || []).filter((tag) => !uploadTagState.some((entry) => entry.value === tag));
    renderUploadTagSuggestions();
  } catch (error) {
    if (error.name !== "AbortError") {
      console.error(error);
    }
  }
}

function syncLinkUploadTagsField() {
  linkUploadTagsHidden.value = linkUploadTagState.map((tag) => tag.value).join(", ");
}

function resetLinkUploadTags() {
  linkUploadTagState = [];
  linkUploadSuggestionState = [];
  activeLinkUploadSuggestionIndex = -1;
  if (linkUploadTagSuggestionAbortController) {
    linkUploadTagSuggestionAbortController.abort();
    linkUploadTagSuggestionAbortController = null;
  }
  linkUploadTagsInput.value = "";
  syncLinkUploadTagsField();
  renderLinkUploadTagEditor();
  renderLinkUploadTagSuggestions();
}

function addLinkUploadTag(rawTag) {
  const tag = normalizeTagValue(rawTag);
  if (!tag || linkUploadTagState.some((entry) => entry.value === tag)) return;
  linkUploadTagState = [...linkUploadTagState, createModalTag(tag)];
  linkUploadTagsInput.value = "";
  linkUploadSuggestionState = [];
  activeLinkUploadSuggestionIndex = -1;
  syncLinkUploadTagsField();
  renderLinkUploadTagEditor();
  renderLinkUploadTagSuggestions();
}

function removeLinkUploadTag(tagIdToRemove) {
  linkUploadTagState = linkUploadTagState.filter((tag) => tag.id !== tagIdToRemove);
  if (!normalizeTagValue(linkUploadTagsInput.value)) {
    linkUploadSuggestionState = [];
  }
  syncLinkUploadTagsField();
  renderLinkUploadTagEditor();
  renderLinkUploadTagSuggestions();
}

function renderLinkUploadTagEditor() {
  linkUploadTagChips.innerHTML = "";
  for (const tag of linkUploadTagState) {
    const chip = document.createElement("span");
    chip.className = "tag-token";

    const label = document.createElement("span");
    label.className = "tag-token-label";
    label.textContent = tag.value;

    const removeButton = document.createElement("button");
    removeButton.type = "button";
    removeButton.className = "tag-token-remove";
    removeButton.setAttribute("aria-label", `Remove ${tag.value}`);
    removeButton.textContent = "×";
    removeButton.addEventListener("click", (event) => {
      event.preventDefault();
      event.stopPropagation();
      removeLinkUploadTag(tag.id);
      linkUploadTagsInput.focus();
    });

    chip.append(label, removeButton);
    linkUploadTagChips.appendChild(chip);
  }
}

function renderLinkUploadTagSuggestions() {
  renderTagSuggestionList(linkUploadTagsInput, linkUploadTagSuggestions, linkUploadSuggestionState, activeLinkUploadSuggestionIndex,
    (index) => { activeLinkUploadSuggestionIndex = index; }, addLinkUploadTag);
}

async function fetchLinkUploadTagSuggestions() {
  if (!canAdd()) return;
  const needle = normalizeTagValue(linkUploadTagsInput.value);
  if (!needle) {
    if (linkUploadTagSuggestionAbortController) {
      linkUploadTagSuggestionAbortController.abort();
      linkUploadTagSuggestionAbortController = null;
    }
    linkUploadSuggestionState = [];
    renderLinkUploadTagSuggestions();
    return;
  }

  if (linkUploadTagSuggestionAbortController) {
    linkUploadTagSuggestionAbortController.abort();
  }

  linkUploadTagSuggestionAbortController = new AbortController();

  try {
    const response = await fetch(`/api/tags?q=${encodeURIComponent(needle)}`, {
      signal: linkUploadTagSuggestionAbortController.signal,
    });
    if (!response.ok) {
      return;
    }

    const payload = await response.json();
    if (normalizeTagValue(linkUploadTagsInput.value) !== needle) {
      return;
    }
    linkUploadSuggestionState = (payload.tags || []).filter((tag) => !linkUploadTagState.some((entry) => entry.value === tag));
    renderLinkUploadTagSuggestions();
  } catch (error) {
    if (error.name !== "AbortError") {
      console.error(error);
    }
  }
}

// Meme uploads send each selected file in its own POST /api/memes request.
// Cloudflare refuses any request body over 100 MB, so the single multipart
// request the form used to send failed whole as soon as a selection added up
// to 100 MB. Per-file requests also let the server save one file while the
// next is still on its way, and let one failed file be retried on its own.
const MEME_UPLOAD_CONCURRENCY = 2;
// The first try plus two retries, for a dropped connection, a 5xx or a 429.
// Sending a file again is safe: the server deduplicates by content hash.
const MEME_UPLOAD_MAX_ATTEMPTS = 3;
const MEME_UPLOAD_RETRY_DELAYS_MS = Object.freeze([1500, 4000]);
// Cloudflare's request-body limit on the Free and Pro plans.
const CLOUDFLARE_MAX_UPLOAD_BYTES = 100 * 1000 * 1000;

// buildMemeUploadFormData makes one file's request body: the form's other
// fields (tags and notes), repeated for every file, then the file. The fields
// go first so that a server streaming the body would see them before the
// file's bytes.
function buildMemeUploadFormData(file, fields) {
  const formData = new FormData();
  for (const [name, value] of fields) {
    formData.append(name, value);
  }
  formData.append("file", file, file.name);
  return formData;
}

// sendMemeUploadRequest posts one file with XMLHttpRequest, which reports
// upload progress where fetch does not. It is a same-origin request like
// fetch's, so the session cookie, Origin and Sec-Fetch-Site go with it and
// the server's cross-origin protection still applies. It never rejects: a
// dropped connection resolves with status 0. onProgress gets the bytes sent
// and the body's size; onSent fires once the last byte is out.
function sendMemeUploadRequest(formData, { onProgress, onSent } = {}) {
  return new Promise((resolve) => {
    const request = new XMLHttpRequest();
    const failed = () => resolve({ status: 0, contentType: "", body: "" });
    request.open("POST", "/api/memes");
    request.upload.addEventListener("progress", (event) => {
      if (event.lengthComputable) onProgress?.(event.loaded, event.total);
    });
    request.upload.addEventListener("load", () => onSent?.());
    request.addEventListener("load", () => resolve({
      status: request.status,
      contentType: request.getResponseHeader("content-type") || "",
      body: request.responseText || "",
    }));
    request.addEventListener("error", failed);
    request.addEventListener("abort", failed);
    request.addEventListener("timeout", failed);
    request.send(formData);
  });
}

function waitForMemeUploadRetry(ms) {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}

// memeUploadOutcome reads one request's result for file: "created",
// "duplicate", "auth" (signed out or not allowed, which stops the batch), or
// "failed" with a message naming the file, marked retryable when sending it
// again could work.
function memeUploadOutcome(file, result) {
  const name = file.name || "A file";
  const status = Number(result?.status) || 0;
  const contentType = result?.contentType || "";
  const body = String(result?.body || "");
  if (status === 401 || status === 403) {
    return { kind: "auth", status };
  }
  if (status >= 200 && status < 300) {
    let payload = null;
    try {
      payload = JSON.parse(body);
    } catch {
      payload = null;
    }
    if (Number(payload?.created) > 0 && Array.isArray(payload.memes)) {
      return { kind: "created", memes: payload.memes };
    }
    const duplicate = Array.isArray(payload?.duplicates) ? payload.duplicates[0] : null;
    if (duplicate) {
      return { kind: "duplicate", existing: duplicate.existing || null, pendingDelete: Boolean(duplicate.pending_delete) };
    }
    const failure = Array.isArray(payload?.failed) ? payload.failed[0] : null;
    return { kind: "failed", message: `${name} could not be saved: ${failure?.error || "the server sent an unexpected reply"}.` };
  }

  const isHTML = contentType.includes("text/html") || body.toLowerCase().includes("<html");
  if (status === 413) {
    // Cloudflare's 413 is an HTML page. The server's own limit
    // (MEMEINDEX_MAX_UPLOAD_BYTES) answers in plain text, and is what an
    // upload on the local network runs into, so 100 MB would be wrong there.
    if (isHTML || !body.trim()) return { kind: "failed", message: uploadTooLargeMessage(name) };
    return { kind: "failed", message: `${name} is larger than the server's upload limit.` };
  }
  if (status === 0) {
    // Cloudflare answers 413 from the Content-Length alone and closes the
    // connection while the browser is still sending, which a browser can
    // report as a network error instead of the 413.
    if (file.size > CLOUDFLARE_MAX_UPLOAD_BYTES) return { kind: "failed", message: uploadTooLargeMessage(name) };
    return { kind: "failed", retryable: true, message: `${name} could not be uploaded because the connection failed. Check your connection and try again.` };
  }

  const detail = isHTML ? "" : apiErrorMessageFromBody(status, contentType, body, "").replace(/[.\s]+$/, "");
  return {
    kind: "failed",
    retryable: status >= 500 || status === 429,
    message: `${name} could not be uploaded: ${detail || `the server answered ${status}`}.`,
  };
}

// memeUploadMayHaveSaved reports whether a failed attempt may still have
// saved the file: the connection dropped, or a gateway gave up, after the
// last byte reached the server. A 500 or 503 comes from the server itself,
// which saved nothing.
function memeUploadMayHaveSaved(result) {
  return [0, 502, 504, 520, 522, 524].includes(Number(result?.status) || 0);
}

// uploadOneMemeFile sends one file, retrying what is worth retrying, and
// records its outcome on the entry. It never rejects.
async function uploadOneMemeFile(entry, batch, { fields, send, wait, onChange }) {
  const size = entry.file.size || 0;
  for (let attempt = 1; ; attempt += 1) {
    entry.attempt = attempt;
    entry.phase = "uploading";
    entry.sentBytes = 0;
    onChange(batch);
    let result;
    try {
      result = await send(buildMemeUploadFormData(entry.file, fields), {
        onProgress: (loaded, total) => {
          entry.sentBytes = total > 0 ? Math.min(size, (size * loaded) / total) : 0;
          onChange(batch);
        },
        onSent: () => {
          entry.sentBytes = size;
          entry.phase = "processing";
          onChange(batch);
        },
      });
    } catch (error) {
      console.error(error);
      entry.outcome = { kind: "failed", message: `${entry.file.name || "A file"} could not be uploaded.` };
      break;
    }

    let outcome = memeUploadOutcome(entry.file, result);
    if (outcome.kind === "failed" && outcome.retryable && entry.phase === "processing" && memeUploadMayHaveSaved(result)) {
      entry.mayHaveSaved = true;
    }
    if (outcome.kind === "duplicate" && entry.mayHaveSaved && outcome.existing) {
      // The earlier attempt's response was lost, not its save: the copy the
      // server found is almost certainly the one this upload made.
      outcome = { kind: "created", memes: [outcome.existing] };
    }
    if (outcome.kind === "failed" && outcome.retryable && attempt < MEME_UPLOAD_MAX_ATTEMPTS) {
      entry.phase = "retrying";
      entry.sentBytes = 0;
      onChange(batch);
      await wait(MEME_UPLOAD_RETRY_DELAYS_MS[Math.min(attempt, MEME_UPLOAD_RETRY_DELAYS_MS.length) - 1]);
      continue;
    }
    entry.outcome = outcome;
    break;
  }
  entry.phase = "done";
  entry.sentBytes = size;
  onChange(batch);
}

// runMemeUploadBatch uploads files at most MEME_UPLOAD_CONCURRENCY at a time,
// one request each, and resolves with the batch: one entry per file holding
// its outcome. A failed file does not stop the others, but a 401 or 403 does
// stop further files from starting: the session ended or upload permission
// was taken away. It never rejects.
async function runMemeUploadBatch(files, {
  fields = [],
  send = sendMemeUploadRequest,
  wait = waitForMemeUploadRetry,
  onChange = () => {},
} = {}) {
  const entries = Array.from(files, (file) => ({ file, phase: "queued", attempt: 0, sentBytes: 0, outcome: null, mayHaveSaved: false }));
  const batch = { entries, totalBytes: entries.reduce((sum, entry) => sum + (entry.file.size || 0), 0), authStatus: 0 };
  const notify = (current) => {
    try {
      onChange(current);
    } catch (error) {
      console.error(error);
    }
  };
  let next = 0;
  const worker = async () => {
    while (next < entries.length && !batch.authStatus) {
      const entry = entries[next];
      next += 1;
      await uploadOneMemeFile(entry, batch, { fields, send, wait, onChange: notify });
      if (entry.outcome?.kind === "auth") batch.authStatus = entry.outcome.status;
    }
  };
  notify(batch);
  await Promise.all(Array.from({ length: Math.min(MEME_UPLOAD_CONCURRENCY, entries.length) }, worker));
  return batch;
}

// memeUploadProgress sums a batch for the progress display. A finished file
// counts as fully sent whatever its outcome, so the bar ends at 100%.
function memeUploadProgress(batch) {
  let sentBytes = 0;
  let done = 0;
  const active = [];
  for (const entry of batch.entries) {
    sentBytes += entry.sentBytes;
    if (entry.outcome) done += 1;
    else if (entry.phase !== "queued") active.push(entry);
  }
  const total = batch.entries.length;
  const fraction = batch.totalBytes > 0 ? sentBytes / batch.totalBytes : (total > 0 ? done / total : 1);
  return { percent: Math.min(100, Math.floor(fraction * 100)), sentBytes, totalBytes: batch.totalBytes, done, total, active };
}

function describeActiveMemeUpload(entry) {
  const name = entry.file.name || "File";
  if (entry.phase === "processing") return `${name}: processing...`;
  if (entry.phase === "retrying") return `${name}: retrying...`;
  return entry.attempt > 1 ? `${name} (attempt ${entry.attempt} of ${MEME_UPLOAD_MAX_ATTEMPTS})` : name;
}

function renderMemeUploadProgress(batch) {
  const progress = memeUploadProgress(batch);
  let headline = `Uploading ${progress.total} files (${progress.done} done)...`;
  if (progress.total === 1) {
    const phase = progress.active[0]?.phase;
    headline = phase === "processing" ? "Processing..." : phase === "retrying" ? "Connection problem, retrying..." : "Uploading...";
  }
  if (uploadBusyMessage) uploadBusyMessage.textContent = headline;
  if (uploadProgressBar) uploadProgressBar.style.width = `${progress.percent}%`;
  uploadProgressTrack?.setAttribute("aria-valuenow", String(progress.percent));
  if (uploadProgressPercent) uploadProgressPercent.textContent = `${progress.percent}%`;
  if (uploadProgressBytes) uploadProgressBytes.textContent = `${formatSize(progress.sentBytes)} / ${formatSize(progress.totalBytes)}`;
  if (uploadProgressFile) uploadProgressFile.textContent = progress.active.map(describeActiveMemeUpload).join("\n");
}

// summarizeMemeUploadBatch sorts a finished batch's files by outcome. Files a
// 401 or 403 kept from starting are notStarted.
function summarizeMemeUploadBatch(batch) {
  const summary = { created: [], duplicates: [], failures: [], notStarted: [], authStatus: batch.authStatus };
  for (const entry of batch.entries) {
    const outcome = entry.outcome;
    if (!outcome || outcome.kind === "auth") summary.notStarted.push(entry.file);
    else if (outcome.kind === "created") summary.created.push(...outcome.memes);
    else if (outcome.kind === "duplicate") summary.duplicates.push(entry.file);
    else summary.failures.push({ file: entry.file, message: outcome.message });
  }
  return summary;
}

// describeMemeUploadSummary words the end of a batch: what was uploaded and
// skipped, then why each failed file failed (the first few of them).
function describeMemeUploadSummary(summary) {
  const created = summary.created.length;
  const skipped = summary.duplicates.length;
  const failed = summary.failures.length;
  const notStarted = summary.notStarted.length;
  const duplicateNames = skipped <= 3 ? ` (${summary.duplicates.map((file) => file.name).join(", ")})` : "";
  const duplicates = `${skipped} duplicate${skipped === 1 ? "" : "s"} skipped${duplicateNames}`;
  if (failed === 0 && notStarted === 0) {
    if (created > 0 && skipped > 0) return `${created} uploaded, ${duplicates}.`;
    if (created > 1) return `${created} files uploaded.`;
    if (skipped > 0) return `${duplicates}.`;
    return "Upload complete.";
  }
  const counts = [
    created > 0 ? `${created} uploaded` : "",
    skipped > 0 ? duplicates : "",
    failed > 0 ? `${failed} failed` : "",
    notStarted > 0 ? `${notStarted} not sent` : "",
  ].filter(Boolean).join(", ");
  const shown = summary.failures.slice(0, 3).map((failure) => failure.message);
  if (failed > 3) shown.push(`${failed - 3} more could not be uploaded.`);
  return [`${counts}.`, ...shown].join(" ");
}

// finishMemeUploadBatch reports a finished batch. When every file went in it
// clears the form and closes the dialog; otherwise the dialog stays open with
// the reasons, and only the files still to send stay selected (with the tags
// and notes), so pressing Upload again retries just those. The grid refreshes
// in the background either way instead of holding the dialog open.
async function finishMemeUploadBatch(summary) {
  if (summary.created.length > 0) {
    loadInitialMemes().catch((error) => console.error(error));
  }
  const message = describeMemeUploadSummary(summary);
  uploadStatus.textContent = message;
  const unsent = [...summary.failures.map((failure) => failure.file), ...summary.notStarted];
  if (summary.authStatus) {
    setUploadFiles(unsent);
    await expectAuthorized({ status: summary.authStatus, ok: false }, "Upload failed.");
    return;
  }
  if (unsent.length > 0) {
    setUploadFiles(unsent);
    showToast(message, "error", { title: "Upload", duration: 8000 });
    return;
  }
  uploadForm.reset();
  resetUploadTags();
  clearUploadPreview();
  showToast(message, "success", { title: "Upload", duration: 3400 });
  uploadModal.close();
}

// submitUploadForm uploads the selected files. Whatever happens, the dialog
// leaves its busy state at the end, so it can never stay stuck on
// "Uploading...".
async function submitUploadForm(event) {
  event.preventDefault();
  if (isModalBusy(uploadModal)) return;
  if (!canAdd()) {
    uploadStatus.textContent = "You do not have permission to upload.";
    return;
  }
  const files = Array.from(uploadFileInput.files || []);
  if (files.length === 0) {
    uploadStatus.textContent = "Choose at least one file first.";
    return;
  }

  uploadStatus.textContent = "";
  setModalBusyState(uploadModal, uploadBusyOverlay, uploadBusyMessage, true, files.length > 1 ? `Uploading ${files.length} files...` : "Uploading...");
  try {
    syncUploadTagsField();
    const fields = [...new FormData(uploadForm)].filter(([, value]) => typeof value === "string");
    const batch = await runMemeUploadBatch(files, { fields, onChange: renderMemeUploadProgress });
    await finishMemeUploadBatch(summarizeMemeUploadBatch(batch));
  } catch (error) {
    // Uploads report their own failures, so this is a bug, possibly after
    // some files went in.
    console.error(error);
    uploadStatus.textContent = "Something went wrong while uploading. Check the vault before uploading again.";
  } finally {
    setModalBusyState(uploadModal, uploadBusyOverlay, uploadBusyMessage, false);
  }
}

function openUploadDialog() {
  if (!canAdd()) return;
  setModalBusyState(uploadModal, uploadBusyOverlay, uploadBusyMessage, false);
  uploadStatus.textContent = "";
  uploadForm.reset();
  resetUploadTags();
  clearUploadPreview();
  setUploadDragActive(false);
  uploadDragDepth = 0;
  uploadModal.showModal();
}

function openVideoImportDialog() {
	if (!canAdd()) return;
	setModalBusyState(linkUploadModal, linkUploadBusyOverlay, linkUploadBusyMessage, false);
	linkUploadStatus.textContent = "";
	linkUploadForm?.reset();
	resetLinkUploadTags();
	linkUploadModal?.showModal();
}

function openAddVaultDialog() {
	if (!canAdd()) return;
	addVaultModal?.showModal();
}
