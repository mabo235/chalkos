// The interactive parts of the course, on every page of every chalkos site. A page marks a
// container with one of four classes, and this script turns it into controls over the figure
// that the container's data-figure names:
//
//   course-steps    an ordered list, shown one step at a time
//   course-explore  a definition list, one entry for each part of the figure
//   course-trail    a simulated run's trail in a code block, played line by line
//   course-sim      generated states in a JSON script, walked by the reader's choices
//
// Without this script the page shows the whole figure and the container's own list or text.
// docs/contribute/writing-docs.md describes the markup.
(function () {
  "use strict";

  function el(tag, className, text) {
    const e = document.createElement(tag);
    if (className) e.className = className;
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function button(label, className) {
    const b = el("button", className || "course-btn", label);
    b.type = "button";
    return b;
  }

  // keepFocus runs change. If the control that had the focus is gone or disabled afterwards, the
  // focus moves to the first of next() that can take it, so the keyboard stays in the box.
  function keepFocus(box, change, next) {
    const had = box.contains(document.activeElement);
    change();
    const now = document.activeElement;
    if (!had || (box.contains(now) && !now.disabled)) return;
    const to = next().find((control) => control && !control.disabled);
    if (to) to.focus();
  }

  const words = (value) => (value || "").split(/\s+/).filter(Boolean);

  // pairs reads "a=b c='d e'" into [["a", "b"], ["c", "d e"]].
  function pairs(value) {
    const out = [];
    const re = /([^\s=]+)=(?:'([^']*)'|(\S*))/g;
    let m;
    while ((m = re.exec(value || ""))) out.push([m[1], m[2] !== undefined ? m[2] : m[3]]);
    return out;
  }

  function named(figure, attribute, name) {
    return Array.from(figure.querySelectorAll("[" + attribute + "]")).filter(
      (e) => e.getAttribute(attribute) === name
    );
  }

  // A figure remembers how it was drawn, so every view starts from the drawing.
  const drawn = new WeakMap();

  function remember(figure) {
    let d = drawn.get(figure);
    if (!d) {
      d = { states: new Map(), labels: new Map() };
      figure.querySelectorAll("[data-part]").forEach((e) => d.states.set(e, e.getAttribute("data-state")));
      figure.querySelectorAll("[data-label]").forEach((e) => d.labels.set(e, e.textContent));
      drawn.set(figure, d);
    }
    return d;
  }

  // apply shows a view on a figure: set gives parts a state, text rewrites labels, lit lights
  // parts and dims the others, and changed marks the labels that the view has just rewritten
  // and lights their parts.
  function apply(figure, view) {
    if (!figure) return;
    const d = remember(figure);
    d.states.forEach((state, e) => {
      if (state === null) e.removeAttribute("data-state");
      else e.setAttribute("data-state", state);
      e.classList.remove("is-lit");
    });
    d.labels.forEach((text, e) => {
      e.textContent = text;
      e.classList.remove("is-changed");
    });
    (view.set || []).forEach(([part, state]) =>
      named(figure, "data-part", part).forEach((e) => e.setAttribute("data-state", state))
    );
    (view.text || []).forEach(([label, text]) =>
      named(figure, "data-label", label).forEach((e) => (e.textContent = text))
    );
    (view.changed || []).forEach((label) =>
      named(figure, "data-label", label).forEach((e) => {
        e.classList.add("is-changed");
        const part = e.closest("[data-part]");
        if (part) part.classList.add("is-lit");
      })
    );
    (view.lit || []).forEach((part) =>
      named(figure, "data-part", part).forEach((e) => e.classList.add("is-lit"))
    );
    figure.classList.toggle("is-stepping", !!figure.querySelector(".is-lit"));
  }

  function figureOf(box) {
    return box.dataset.figure ? document.getElementById(box.dataset.figure) : null;
  }

  // Steps: the list's items one at a time. A step's data-set and data-text hold from that step
  // on; its data-lit, and what it sets itself, are lit for that step alone.
  function steps(box) {
    const list = box.querySelector("ol");
    if (!list) return;
    const figure = figureOf(box);
    const items = Array.from(list.children);
    let at = 0;

    const bar = el("div", "course-bar");
    const back = button("Back");
    const next = button("Next", "course-btn course-btn--primary");
    const dots = el("div", "course-dots");
    items.forEach((item, i) => {
      item.value = i + 1;
      const dot = button(String(i + 1), "course-dot");
      dot.setAttribute("aria-label", "Step " + (i + 1) + " of " + items.length);
      dot.addEventListener("click", () => show(i));
      dots.append(dot);
    });
    bar.append(back, dots, next);
    box.insertBefore(bar, list);
    list.setAttribute("aria-live", "polite");

    function show(i) {
      at = Math.max(0, Math.min(items.length - 1, i));
      const set = [];
      const text = [];
      items.forEach((item, j) => {
        item.hidden = j !== at;
        dots.children[j].classList.toggle("is-current", j === at);
        dots.children[j].classList.toggle("is-done", j < at);
        if (j <= at) {
          set.push(...pairs(item.dataset.set));
          text.push(...pairs(item.dataset.text));
        }
      });
      keepFocus(bar, () => {
        back.disabled = at === 0;
        next.disabled = at === items.length - 1;
      }, () => [next, back]);
      const own = pairs(items[at].dataset.set).map((p) => p[0]);
      apply(figure, {
        set,
        text,
        lit: words(items[at].dataset.lit).concat(own),
        changed: pairs(items[at].dataset.text).map((p) => p[0]),
      });
    }

    back.addEventListener("click", () => show(at - 1));
    next.addEventListener("click", () => show(at + 1));
    bar.addEventListener("keydown", (event) => {
      if (event.key === "ArrowRight") show(at + 1);
      else if (event.key === "ArrowLeft") show(at - 1);
      else return;
      event.preventDefault();
    });
    show(0);
  }

  // Explore: each term of the list names a part. Choosing the part, in the figure or by its
  // name below it, lights the part and shows its entry.
  function explore(box) {
    const list = box.querySelector("dl");
    if (!list) return;
    const figure = figureOf(box);
    const entries = [];
    Array.from(list.children).forEach((child) => {
      if (child.tagName === "DT") entries.push({ name: child.textContent.trim(), part: child.dataset.part, lit: words(child.dataset.lit), body: [] });
      else if (child.tagName === "DD" && entries.length) entries[entries.length - 1].body.push(child);
    });

    const chips = el("div", "course-chips");
    const panel = el("div", "course-panel");
    panel.setAttribute("aria-live", "polite");
    panel.append(el("p", "course-hint", "Choose a part of the figure, or a name here."));

    function choose(entry) {
      entries.forEach((e) => e.chip.setAttribute("aria-pressed", String(e === entry)));
      const title = el("p", "course-panel__title", entry.name);
      panel.replaceChildren(title, ...entry.body.map((dd) => {
        const body = el("div", "course-panel__body");
        body.append(...Array.from(dd.childNodes).map((n) => n.cloneNode(true)));
        return body;
      }));
      apply(figure, { lit: (entry.part ? [entry.part] : []).concat(entry.lit) });
    }

    entries.forEach((entry) => {
      entry.chip = button(entry.name, "course-chip");
      entry.chip.setAttribute("aria-pressed", "false");
      entry.chip.addEventListener("click", () => choose(entry));
      chips.append(entry.chip);
      if (!figure || !entry.part) return;
      named(figure, "data-part", entry.part).forEach((part) => {
        part.classList.add("is-choice");
        part.setAttribute("tabindex", "0");
        part.setAttribute("role", "button");
        part.setAttribute("aria-label", entry.name);
        part.addEventListener("click", () => choose(entry));
        part.addEventListener("keydown", (event) => {
          if (event.key !== "Enter" && event.key !== " ") return;
          event.preventDefault();
          choose(entry);
        });
      });
    });
    list.hidden = true;
    box.append(chips, panel);
  }

  // parseTrail splits a trail into its nodes, which its wave lines name, and its lines. A line
  // that starts with a node's name belongs to the node, and every other line to the run.
  function parseTrail(text) {
    const nodes = [];
    const lines = [];
    text.split("\n").forEach((raw) => {
      const line = raw.replace(/\s+$/, "");
      if (!line) return;
      const m = /^([^:\s][^:]*): (.*)$/.exec(line);
      const subject = m ? m[1] : "";
      if (/^wave \d+$/.test(subject)) {
        m[2].split(/[,\s]+/).filter(Boolean).forEach((n) => nodes.includes(n) || nodes.push(n));
        lines.push({ lane: "", text: line });
        return;
      }
      if (!nodes.includes(subject)) {
        lines.push({ lane: "", text: line });
        return;
      }
      const hook = / on ([^\s:]+): (OK|RETRY|DENIED|FAILED)\b/.exec(m[2]);
      lines.push({ lane: subject, text: m[2], on: hook ? hook[1] : "" });
    });
    return { nodes, lines };
  }

  // What a node's tile shows of the node's newest line. The words are the engine's own.
  function nodeState(text) {
    if (/found healthy/.test(text)) return "blessed";
    if (/rolled back|fell back/.test(text)) return "bad";
    if (/rebooting|activated/.test(text)) return "trial";
    if (/installed/.test(text)) return "staged";
    if (/installing/.test(text)) return "written";
    return "";
  }

  // The steps a node goes through in an upgrade or a reboot, as the engine's lines tell them:
  // the lines a step shows in, and which of a node's lines passes it. A step of several hooks is
  // passed with its last one. The node is held once it goes on to activate or to reboot, and
  // released once its last afterReboot hook answers OK.
  const first = (re) => (texts) => texts.findIndex((t) => re.test(t));
  const last = (re, texts) => texts.reduce((at, t, i) => (re.test(t) ? i : at), -1);
  const phases = [
    ["staged", /^installed /, first(/^installed /)],
    ["held", /^beforeReboot /, (texts) => {
      const on = texts.findIndex((t) => /^(activated|rebooting) /.test(t));
      return on < 0 ? -1 : last(/^beforeReboot /, texts.slice(0, on));
    }],
    ["activated", /^activated /, first(/^activated /)],
    ["rebooting", /^rebooting /, first(/^rebooting /)],
    ["healthy", /found healthy/, first(/found healthy/)],
    ["released", /^afterReboot /, (texts) => {
      const at = last(/^afterReboot /, texts);
      return at >= 0 && answerOf(texts[at]) === "ok" ? at : -1;
    }],
  ];

  function answerOf(text) {
    const m = /\b(OK|RETRY|DENIED|FAILED)\b/.exec(text);
    return m ? m[1].toLowerCase() : "";
  }

  // Trail: one tile for the run and one for each node, and the lines below them, one more with
  // each step. A node's tile marks the steps the node has passed, of those the trail has at all.
  function trail(box) {
    const code = box.querySelector("pre code") || box.querySelector("pre");
    if (!code) return;
    const parsed = parseTrail(code.textContent);
    const source = box.firstElementChild;
    let shown = 0;
    let timer = null;

    const used = phases.filter(([, re]) => parsed.lines.some((l) => l.lane && re.test(l.text)));
    const tiles = el("div", "course-tiles");
    const tile = {};
    const pips = {};
    // For each node, the number of its lines that must show before each step counts as passed.
    const passed = {};
    [""].concat(parsed.nodes).forEach((name) => {
      const t = el("div", "course-tile");
      t.append(el("span", "course-tile__name", name || "run"));
      if (name && used.length) {
        const row = el("ol", "course-pips");
        pips[name] = used.map(([phase]) => row.appendChild(el("li", "course-pip", phase)));
        const texts = parsed.lines.filter((l) => l.lane === name).map((l) => l.text);
        passed[name] = used.map(([, , at]) => at(texts) + 1);
        t.append(row);
      }
      t.append(el("span", "course-tile__line"));
      tile[name] = t;
      tiles.append(t);
    });
    const log = el("ol", "course-log");
    log.setAttribute("aria-live", "polite");
    const bar = el("div", "course-bar");
    const back = button("Back");
    const next = button("Next", "course-btn course-btn--primary");
    const play = button("Play");
    const reset = button("Reset");
    const count = el("span", "course-count");
    bar.append(back, next, play, reset, count);

    function show(n) {
      shown = Math.max(0, Math.min(parsed.lines.length, n));
      const newest = shown ? parsed.lines[shown - 1] : null;
      Object.keys(tile).forEach((name) => {
        const mine = parsed.lines.slice(0, shown).filter((l) => l.lane === name);
        const last = mine.length ? mine[mine.length - 1].text : "";
        const t = tile[name];
        t.lastChild.textContent = last || "waits";
        if (name) t.dataset.state = last ? nodeState(mine.map((l) => l.text).reverse().find(nodeState) || "") : "";
        (pips[name] || []).forEach((pip, i) => {
          const done = passed[name][i] > 0 && mine.length >= passed[name][i];
          pip.classList.toggle("is-done", done);
          if (done) pip.setAttribute("aria-label", used[i][0] + ", done");
          else pip.removeAttribute("aria-label");
        });
        t.classList.toggle("is-lit", !!newest && newest.lane === name);
        t.classList.toggle("is-asked", !!newest && !!newest.on && newest.on === name && newest.lane !== name);
      });
      log.replaceChildren(...parsed.lines.slice(0, shown).map((l, i) => {
        const item = el("li", "course-log__line");
        if (i === shown - 1) item.classList.add("is-new");
        const answer = answerOf(l.text);
        if (answer) item.dataset.answer = answer;
        item.append(el("span", "course-log__lane", l.lane || "run"), el("span", "course-log__text", l.text));
        return item;
      }));
      log.scrollTop = log.scrollHeight;
      count.textContent = shown + " of " + parsed.lines.length + " lines";
      keepFocus(bar, () => {
        back.disabled = shown === 0;
        next.disabled = shown === parsed.lines.length;
        reset.disabled = shown === 0;
      }, () => [next, reset, play]);
      if (shown === parsed.lines.length) stop();
    }

    function stop() {
      if (timer) clearInterval(timer);
      timer = null;
      play.textContent = "Play";
    }

    back.addEventListener("click", () => { stop(); show(shown - 1); });
    next.addEventListener("click", () => { stop(); show(shown + 1); });
    reset.addEventListener("click", () => { stop(); show(0); });
    play.addEventListener("click", () => {
      if (timer) return stop();
      if (shown === parsed.lines.length) show(0);
      play.textContent = "Pause";
      timer = setInterval(() => show(shown + 1), 700);
    });
    bar.addEventListener("keydown", (event) => {
      if (event.key === "ArrowRight") show(shown + 1);
      else if (event.key === "ArrowLeft") show(shown - 1);
      else return;
      stop();
      event.preventDefault();
    });

    source.hidden = true;
    box.append(tiles, bar, log);
    show(0);
  }

  // Sim: the states docgen wrote. Each state offers its actions, and each action says what it did.
  function sim(box) {
    const script = box.querySelector('script[type="application/json"]');
    if (!script) return;
    const data = JSON.parse(script.textContent);
    const figure = figureOf(box);
    const path = [{ state: data.start, label: "", says: "" }];

    Array.from(box.children).forEach((child) => child !== script && child.remove());
    const title = el("p", "course-sim__title");
    const says = el("p", "course-sim__says");
    const status = el("pre", "course-sim__status");
    const actions = el("div", "course-sim__actions");
    const foot = el("div", "course-bar");
    const back = button("Undo");
    const reset = button("Start over");
    const taken = el("span", "course-count");
    foot.append(back, reset, taken);
    const live = el("div", "course-sim__state");
    live.setAttribute("aria-live", "polite");
    live.append(title, says, status);
    box.append(live, actions, foot);

    function show() {
      const state = data.states[path[path.length - 1].state];
      title.textContent = state.title;
      says.textContent = path[path.length - 1].says || state.says || "";
      status.textContent = state.status || "";
      status.hidden = !state.status;
      keepFocus(box, () => {
        actions.replaceChildren(...(state.actions || []).map((action) => {
          const b = button(action.label, "course-btn course-btn--primary");
          b.addEventListener("click", () => {
            path.push({ state: action.to, label: action.label, says: action.says });
            show();
          });
          return b;
        }));
        back.disabled = reset.disabled = path.length === 1;
      }, () => [actions.firstElementChild, reset]);
      taken.textContent = path.slice(1).map((p) => p.label).join(" → ");
      apply(figure, {
        set: Object.entries(state.set || {}),
        text: Object.entries(state.text || {}),
        lit: state.lit || [],
      });
    }

    back.addEventListener("click", () => { path.pop(); show(); });
    reset.addEventListener("click", () => { path.length = 1; show(); });
    show();
  }

  const kinds = { "course-steps": steps, "course-explore": explore, "course-trail": trail, "course-sim": sim };

  function init() {
    Object.keys(kinds).forEach((name) => {
      document.querySelectorAll("." + name + ":not(.is-enhanced)").forEach((box) => {
        box.classList.add("is-enhanced");
        try {
          kinds[name](box);
        } catch (error) {
          box.classList.remove("is-enhanced");
          console.error("course:", name, error);
        }
      });
    });
  }

  // The theme's document$ announces each page when it loads pages without a full reload.
  if (window.document$ && typeof window.document$.subscribe === "function") window.document$.subscribe(init);
  else if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
  else init();
})();
