// Every page works without this script. It keeps the numbers up to date on a
// page that is left open, and copies or shares a link with one tap.
"use strict";

const wire = (root) => {
  for (const b of root.querySelectorAll("[data-copy]")) {
    if (!navigator.clipboard) continue;
    b.hidden = false;
    b.addEventListener("click", async () => {
      const text = b.textContent;
      try {
        await navigator.clipboard.writeText(b.dataset.copy);
        b.textContent = "Copied";
      } catch {
        b.parentElement.querySelector("input").select();
      }
      setTimeout(() => { b.textContent = text; }, 2000);
    });
  }
  for (const b of root.querySelectorAll("[data-share]")) {
    if (!navigator.share) continue;
    b.hidden = false;
    b.addEventListener("click", () => navigator.share({ text: b.dataset.share }).catch(() => {}));
  }
  for (const i of root.querySelectorAll(".copy input")) i.addEventListener("focus", () => i.select());
};
wire(document);

let parts = [...document.querySelectorAll("[data-live]")];

const update = async () => {
  if (!document.hidden) {
    try {
      const answer = await fetch(location.pathname, { headers: { Accept: "text/html" } });
      if (new URL(answer.url).pathname !== location.pathname) {
        location.replace(answer.url); // it goes on somewhere else
        return;
      }
      if (answer.ok) {
        const page = new DOMParser().parseFromString(await answer.text(), "text/html");
        const news = page.querySelectorAll("[data-live]");
        parts = parts.map((part, i) => {
          const next = news[i];
          if (!next || news.length !== parts.length) return part;
          for (const d of part.querySelectorAll("details[open][id]")) {
            next.querySelector("#" + d.id)?.setAttribute("open", ""); // what somebody opened stays open
          }
          if (next.innerHTML === part.innerHTML || part.contains(document.activeElement)) return part;
          part.replaceWith(next);
          return next;
        });
      }
    } catch {
      // offline: try again next time
    }
  }
  wait();
};
const wait = () => setTimeout(update, 1000 * Math.min(...parts.map((p) => Number(p.dataset.live))));
if (parts.length) wait();
