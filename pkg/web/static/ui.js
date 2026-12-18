// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

(() => {
  "use strict";

  document.addEventListener("submit", (event) => {
    const form = event.target;
    if (!(form instanceof HTMLFormElement)) {
      return;
    }
    const btn = event.submitter || form.querySelector('button[type="submit"]');
    if (!(btn instanceof HTMLButtonElement) || !btn.dataset.pendingLabel) {
      return;
    }
    if (btn.disabled) {
      event.preventDefault();
      return;
    }
    if (btn.dataset.originalLabel === undefined) {
      btn.dataset.originalLabel = btn.textContent;
    }
    btn.disabled = true;
    btn.classList.add("is-loading");
    btn.setAttribute("aria-busy", "true");
    btn.textContent = btn.dataset.pendingLabel;
  });

  window.addEventListener("pageshow", () => {
    for (const btn of document.querySelectorAll("button.is-loading[data-pending-label]")) {
      if (btn.dataset.originalLabel !== undefined) {
        btn.textContent = btn.dataset.originalLabel;
        delete btn.dataset.originalLabel;
      }
      btn.classList.remove("is-loading");
      btn.removeAttribute("aria-busy");
      btn.disabled = false;
    }
  });

  function replaceIfChanged(cur, next) {
    const curDetails = cur.querySelectorAll("details");
    const nextDetails = next.querySelectorAll("details");
    for (let i = 0; i < curDetails.length && i < nextDetails.length; i++) {
      nextDetails[i].open = curDetails[i].open;
    }
    if (cur.outerHTML !== next.outerHTML) {
      cur.replaceWith(document.importNode(next, true));
    }
  }

  function patchTranscript(cur, next) {
    const curCards = cur.querySelectorAll(":scope > .message-card");
    const nextCards = next.querySelectorAll(":scope > .message-card");
    if (curCards.length === 0 || nextCards.length < curCards.length) {
      replaceIfChanged(cur, next);
      return;
    }
    for (let i = 0; i < curCards.length; i++) {
      replaceIfChanged(curCards[i], nextCards[i]);
    }
    for (let i = curCards.length; i < nextCards.length; i++) {
      cur.appendChild(document.importNode(nextCards[i], true));
    }
  }

  function patchMessageForm(cur, next) {
    const curForm = cur.querySelector("form");
    const nextForm = next.querySelector("form");
    if (!curForm || !nextForm) {
      replaceIfChanged(cur, next);
      return;
    }
    const curBtn = curForm.querySelector('button[type="submit"]');
    const nextBtn = nextForm.querySelector('button[type="submit"]');
    if (curBtn && nextBtn && curBtn.disabled !== nextBtn.disabled) {
      curBtn.disabled = nextBtn.disabled;
    }
    const curCSRF = curForm.querySelector('input[name="csrf"]');
    const nextCSRF = nextForm.querySelector('input[name="csrf"]');
    if (curCSRF && nextCSRF && curCSRF.value !== nextCSRF.value) {
      curCSRF.value = nextCSRF.value;
    }
  }

  function patchMain(curMain, nextMain) {
    const curChildren = Array.from(curMain.children);
    const nextChildren = Array.from(nextMain.children);
    for (let i = 0; i < nextChildren.length; i++) {
      const nextChild = nextChildren[i];
      const curChild = curChildren[i];
      if (!curChild) {
        curMain.appendChild(document.importNode(nextChild, true));
      } else if (curChild.classList.contains("transcript-container") && nextChild.classList.contains("transcript-container")) {
        patchTranscript(curChild, nextChild);
      } else if (curChild.classList.contains("message-form-section") && nextChild.classList.contains("message-form-section")) {
        patchMessageForm(curChild, nextChild);
      } else {
        replaceIfChanged(curChild, nextChild);
      }
    }
    for (let i = nextChildren.length; i < curChildren.length; i++) {
      curChildren[i].remove();
    }
  }

  function startAutoRefresh() {
    const main = document.querySelector("main[data-refresh-interval]");
    let intervalMs = main ? Number(main.dataset.refreshInterval) : 0;
    if (!main || !Number.isFinite(intervalMs) || intervalMs <= 0) {
      return;
    }

    let timerId = null;
    let inFlight = false;
    let stopped = false;

    function clearTimer() {
      if (timerId !== null) {
        window.clearTimeout(timerId);
        timerId = null;
      }
    }

    function schedule() {
      if (!stopped && !document.hidden && !inFlight && timerId === null) {
        timerId = window.setTimeout(poll, intervalMs);
      }
    }

    function onVisibilityChange() {
      if (document.hidden) {
        clearTimer();
      } else if (!stopped && !inFlight) {
        clearTimer();
        poll();
      }
    }

    async function poll() {
      if (stopped || document.hidden || inFlight) {
        return;
      }
      clearTimer();
      inFlight = true;
      try {
        const resp = await fetch(window.location.href, {
          credentials: "same-origin",
          cache: "no-store",
        });
        if (resp.redirected || resp.status === 401 || resp.status === 403 || resp.status === 404) {
          stopped = true;
          return;
        }
        if (!resp.ok) {
          return;
        }
        const doc = new DOMParser().parseFromString(await resp.text(), "text/html");
        const nextMain = doc.querySelector("main.main-content");
        if (!nextMain) {
          return;
        }
        if (doc.title && doc.title !== document.title) {
          document.title = doc.title;
        }
        patchMain(main, nextMain);
        const rawInterval = nextMain.getAttribute("data-refresh-interval");
        const nextInterval = Number(rawInterval);
        if (rawInterval && Number.isFinite(nextInterval) && nextInterval > 0) {
          intervalMs = nextInterval;
          main.setAttribute("data-refresh-interval", rawInterval);
        } else {
          main.removeAttribute("data-refresh-interval");
          stopped = true;
        }
      } catch {
        // Ignore transient network errors and retry on the next tick.
      } finally {
        inFlight = false;
        if (stopped) {
          document.removeEventListener("visibilitychange", onVisibilityChange);
        } else {
          schedule();
        }
      }
    }

    document.addEventListener("visibilitychange", onVisibilityChange);
    schedule();
  }

  startAutoRefresh();
})();
