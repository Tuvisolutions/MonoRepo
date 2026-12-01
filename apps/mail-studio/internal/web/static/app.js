// Mail Studio progressive enhancement. Every page works without this file;
// it adds confirmations, live previews, drag-and-drop and small conveniences.
(function () {
  "use strict";
  const $ = (sel, root) => (root || document).querySelector(sel);
  const $$ = (sel, root) => Array.from((root || document).querySelectorAll(sel));
  const csrf = () => ($('meta[name="csrf"]') || {}).content || "";

  // Confirmation for destructive or outward-facing actions.
  document.addEventListener("submit", (event) => {
    const form = event.target;
    const button = event.submitter;
    const message = (button && button.dataset.confirm) || form.dataset.confirm;
    if (message && !window.confirm(message)) {
      event.preventDefault();
      return;
    }
    if (form.dataset.prompt) {
      const answer = window.prompt(form.dataset.prompt);
      if (answer === null) { event.preventDefault(); return; }
      const field = form.querySelector(`[name="${form.dataset.promptField}"]`);
      if (field) field.value = answer;
    }
    // Prevent double submits on slow provider calls.
    if (!event.defaultPrevented) {
      setTimeout(() => $$("button[type=submit]", form).forEach((b) => { b.disabled = true; }), 0);
    }
  });

  // Auto-submit filter controls.
  $$("[data-autosubmit]").forEach((el) => el.addEventListener("change", () => el.form && el.form.requestSubmit()));

  // Copy placeholder tokens.
  $$("[data-copy]").forEach((el) => el.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(el.dataset.copy);
      const original = el.textContent;
      el.textContent = "copied";
      el.classList.add("copy-ok");
      setTimeout(() => { el.textContent = original; el.classList.remove("copy-ok"); }, 900);
    } catch (_) { /* clipboard unavailable */ }
  }));

  // Label -> key slug on the placeholders page.
  $$("[data-slug-target]").forEach((input) => {
    const target = document.getElementById(input.dataset.slugTarget);
    if (!target) return;
    let touched = false;
    target.addEventListener("input", () => { touched = target.value !== ""; });
    input.addEventListener("input", () => {
      if (touched) return;
      let slug = input.value.toLowerCase().replace(/[^a-z0-9]+/g, "_").replace(/^_+|_+$/g, "");
      if (/^[0-9]/.test(slug)) slug = "f_" + slug;
      target.value = slug.slice(0, 48);
    });
  });

  // Select-all and bulk action buttons on tables.
  $$("[data-select-all]").forEach((master) => {
    const form = master.closest("form");
    const boxes = () => $$('input[name="ids"]', form);
    const bulk = $("[data-bulk-button]", form);
    const sync = () => { if (bulk) bulk.disabled = !boxes().some((b) => b.checked); };
    master.addEventListener("change", () => { boxes().forEach((b) => { b.checked = master.checked; }); sync(); });
    form.addEventListener("change", sync);
    sync();
  });

  // ---------------------------------------------------------- template editor
  const templateForm = $("#template-form");
  if (templateForm) {
    let lastField = $("#body");
    $$("[data-editor]", templateForm).forEach((el) => el.addEventListener("focus", () => { lastField = el; }));
    $$("[data-insert]", templateForm).forEach((chip) => chip.addEventListener("click", () => {
      const field = lastField || $("#body");
      const token = chip.dataset.insert;
      const start = field.selectionStart ?? field.value.length;
      const end = field.selectionEnd ?? field.value.length;
      field.value = field.value.slice(0, start) + token + field.value.slice(end);
      field.focus();
      field.selectionStart = field.selectionEnd = start + token.length;
      schedulePreview();
    }));

    const frame = $("#preview-frame");
    const subjectOut = $("#preview-subject");
    const warn = $("#preview-warn");
    const clientSelect = $("#preview-client");
    let timer = null;
    let seq = 0;
    const schedulePreview = () => { clearTimeout(timer); timer = setTimeout(renderPreview, 350); };
    const escapeHTML = (s) => s.replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
    async function renderPreview() {
      const mine = ++seq;
      const format = (templateForm.querySelector('input[name="format"]:checked') || {}).value || "text";
      try {
        const res = await fetch("/templates/preview", {
          method: "POST",
          headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf() },
          credentials: "same-origin",
          body: JSON.stringify({ subject: $("#subject").value, body: $("#body").value, format, client_id: clientSelect ? clientSelect.value : "" }),
        });
        if (!res.ok) throw new Error(res.status === 401 ? "Your session expired. Sign in again." : "Preview failed");
        const data = await res.json();
        if (mine !== seq) return;
        subjectOut.textContent = data.subject || "(empty subject)";
        const style = "<style>body{margin:18px;font:14px/1.6 system-ui,sans-serif;color:#1f2933;word-wrap:break-word}</style>";
        frame.srcdoc = "<!doctype html><meta charset=utf-8>" + style + data.html;
        const notes = [];
        if (data.unknown && data.unknown.length) notes.push("Unknown placeholders: " + data.unknown.map((k) => "{{" + k + "}}").join(", ") + " — create them or fix the spelling.");
        if (data.missing && data.missing.length) notes.push("Empty for this recipient (no value or fallback): " + data.missing.map((k) => "{{" + k + "}}").join(", "));
        warn.innerHTML = notes.map((n) => "<div>" + escapeHTML(n) + "</div>").join("");
        warn.classList.toggle("hidden", notes.length === 0);
        warn.classList.toggle("notice", false);
      } catch (err) {
        warn.textContent = err.message;
        warn.classList.remove("hidden");
      }
    }
    templateForm.addEventListener("input", schedulePreview);
    templateForm.addEventListener("change", schedulePreview);
    if (clientSelect) clientSelect.addEventListener("change", schedulePreview);
    renderPreview();
  }

  // ------------------------------------------------------------------ upload
  const dropzone = $("#dropzone");
  if (dropzone) {
    const input = $("#file");
    const label = $("#drop-label");
    const form = $("#upload-form");
    const show = () => { if (input.files.length) label.textContent = input.files[0].name; };
    input.addEventListener("change", () => { show(); if (input.files.length) form.requestSubmit(); });
    ["dragenter", "dragover"].forEach((type) => dropzone.addEventListener(type, (e) => { e.preventDefault(); dropzone.classList.add("over"); }));
    ["dragleave", "drop"].forEach((type) => dropzone.addEventListener(type, (e) => { e.preventDefault(); dropzone.classList.remove("over"); }));
    dropzone.addEventListener("drop", (e) => {
      if (!e.dataTransfer || !e.dataTransfer.files.length) return;
      input.files = e.dataTransfer.files;
      show();
      label.textContent = "Uploading " + input.files[0].name + "…";
      form.requestSubmit();
    });
  }

  // ----------------------------------------------------------------- mapping
  $$("[data-map-select]").forEach((select) => {
    const out = select.closest("tr").querySelector("[data-samples-out]");
    const sync = () => {
      const opt = select.selectedOptions[0];
      out.textContent = opt && opt.dataset.samples ? opt.dataset.samples : "";
    };
    select.addEventListener("change", sync);
    sync();
  });
  $$("[data-new-toggle]").forEach((box) => {
    const input = document.getElementById(box.dataset.newToggle);
    const sync = () => { input.disabled = !box.checked; if (box.checked) input.focus(); };
    box.addEventListener("change", sync);
    input.disabled = !box.checked;
  });
  const listModes = $$("[data-list-mode]");
  if (listModes.length) {
    const sync = () => {
      const mode = (listModes.find((r) => r.checked) || {}).value;
      const fresh = $("[data-list-new]");
      const existing = $("[data-list-existing]");
      if (fresh) fresh.disabled = mode !== "new";
      if (existing) existing.disabled = mode !== "existing";
    };
    listModes.forEach((r) => r.addEventListener("change", sync));
    sync();
  }

  // --------------------------------------------------------- account form
  const providerRadios = $$("[data-provider]");
  const fixedProvider = $("[data-provider-fixed]");
  if (providerRadios.length || fixedProvider) {
    const sync = () => {
      const p = fixedProvider ? fixedProvider.value : (providerRadios.find((r) => r.checked) || {}).value;
      $$("[data-only]").forEach((el) => el.classList.toggle("hidden", el.dataset.only !== p));
    };
    providerRadios.forEach((r) => r.addEventListener("change", sync));
    sync();
  }

  // ------------------------------------------------- live campaign progress
  const live = $("[data-live-refresh]");
  if (live) {
    const seconds = parseInt(live.dataset.liveRefresh, 10) || 8;
    setInterval(() => {
      if (document.visibilityState === "visible" && !document.activeElement.closest("form")) window.location.reload();
    }, seconds * 1000);
  }
})();
