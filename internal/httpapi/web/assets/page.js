// Replays recorded deliveries in the drawing. Every step below comes from the
// attempts the server stored; only the waits are shortened.

const office = document.querySelector(".office");
const bulletin = document.getElementById("bulletin");
const messages = JSON.parse(document.getElementById("messages").textContent);
const still = matchMedia("(prefers-reduced-motion: reduce)");
const SVG = "http://www.w3.org/2000/svg";

/* A clock that stops while nobody is looking. */

let onScreen = true;
const tasks = new Set();
let last = 0;
let frame = 0;

function tick(now) {
  const step = Math.min(now - last, 50);
  last = now;
  for (const task of tasks) task(step);
  frame = tasks.size && awake() ? requestAnimationFrame(tick) : 0;
}

function awake() {
  return onScreen && !document.hidden;
}

function wake() {
  office.classList.toggle("asleep", !awake());
  if (frame || !tasks.size || !awake()) return;
  last = performance.now();
  frame = requestAnimationFrame(tick);
}

new IntersectionObserver(([entry]) => {
  onScreen = entry.isIntersecting;
  wake();
}).observe(office);
document.addEventListener("visibilitychange", wake);

const smooth = (t) => t * t * (3 - 2 * t);
const fall = (t) => t * t;

/** Calls draw with 0 to 1 over the given time. Rejects if the show is stopped. */
function tween(show, duration, draw, ease = smooth) {
  return new Promise((resolve, reject) => {
    let elapsed = 0;
    if (still.matches) draw(1);
    const task = (step) => {
      if (show.signal.aborted) {
        tasks.delete(task);
        reject(show.signal.reason);
        return;
      }
      elapsed += step;
      const t = Math.min(elapsed / duration, 1);
      if (!still.matches) draw(ease(t));
      if (t === 1) {
        tasks.delete(task);
        resolve();
      }
    };
    tasks.add(task);
    wake();
  });
}

const pause = (show, duration) => tween(show, duration, () => {});

/* The stage: whichever of the two rooms is visible. */

function stage() {
  const room = [...office.querySelectorAll(".room")].find((svg) => svg.getClientRects().length);
  const find = (name, value) => room.querySelector(`[data-${name}="${value}"]`);
  return {
    room,
    layer: (name) => find("layer", name) ?? find("layer", "inside"),
    path: (name, desk) => find(name, desk),
    hand: (desk) => find("hand", desk),
    pigeon: (desk) => find("pigeon", desk),
    mouth: (desk) => find("mouth", desk),
    arm: room.querySelector("[data-arm]"),
    drawer: room.querySelector("[data-drawer]"),
    neon: room.querySelector(".neon"),
  };
}

function makeCapsule(set) {
  const group = document.createElementNS(SVG, "g");
  const shape = document.createElementNS(SVG, "use");
  shape.setAttribute("href", "#capsule");
  group.append(shape);
  set.layer("inside").append(group);
  return {
    group,
    paint: (name) => shape.setAttribute("class", name),
    put(layer, x, y, angle) {
      const target = set.layer(layer);
      if (group.parentNode !== target) target.append(group);
      group.setAttribute("transform", `translate(${x} ${y}) rotate(${angle})`);
    },
  };
}

function travel(show, set, capsule, path, duration, { backwards = false, layer } = {}) {
  const length = path.getTotalLength();
  const at = (distance) => path.getPointAtLength(Math.max(0, Math.min(length, distance)));
  return tween(show, duration, (t) => {
    const distance = (backwards ? 1 - t : t) * length;
    const here = at(distance);
    const before = at(distance - 6);
    const after = at(distance + 6);
    const angle = (Math.atan2(after.y - before.y, after.x - before.x) * 180) / Math.PI;
    // The first loop of the tube runs behind the painted name.
    const behind = here.y < 338 && here.x < 252;
    capsule.put(layer ?? (behind ? "behind" : "inside"), here.x, here.y, angle);
  });
}

function shake(element, keyframes, duration) {
  if (element && !still.matches) element.animate(keyframes, { duration, easing: "ease-out" });
}

const HOP = [
  { transform: "none" },
  { transform: "translate(0, -20px) rotate(-3deg)" },
  { transform: "none" },
  { transform: "translate(0, -8px)" },
  { transform: "none" },
];
const FLINCH = [
  { transform: "none" },
  { transform: "translate(12px, 4px) rotate(5deg)" },
  { transform: "translate(-4px, 0)" },
  { transform: "none" },
];
const SWING = [
  { transform: "none" },
  { transform: "rotate(-38deg)" },
  { transform: "rotate(16deg)" },
  { transform: "rotate(-30deg)" },
  { transform: "rotate(16deg)" },
  { transform: "none" },
];
const RATTLE = [
  { transform: "none" },
  { transform: "translate(5px, -3px)" },
  { transform: "translate(-5px, 2px)" },
  { transform: "translate(3px, 0)" },
  { transform: "none" },
];
const FLICKER = [{ opacity: 1 }, { opacity: 0.1 }, { opacity: 1 }, { opacity: 0.2 }, { opacity: 1 }];

/* One delivery, from the inspector to its end. */

async function perform(show, journey, say) {
  const set = stage();
  const { event, receiver, desk, status, tries } = journey;
  const capsule = makeCapsule(set);
  show.signal.addEventListener("abort", () => capsule.group.remove());

  say("arrives", { event });
  const route = set.path("route", desk);
  const start = route.getPointAtLength(0);
  capsule.put("inside", start.x, start.y, -90);
  await pause(show, 700);
  await travel(show, set, capsule, route, 1500 + desk * 350);

  for (const attempt of tries) {
    if (attempt.accepted) {
      await accept(show, set, capsule, journey, attempt, say);
      return;
    }
    await fail(show, set, capsule, desk);
    const final = status === "dead" && attempt.number === tries.length;
    if (final) {
      say("last", attempt);
      await bury(show, set, capsule, desk);
      say("buried", { event, receiver });
      return;
    }
    say(attempt.wait ? "waited" : "waiting", { receiver, ...attempt });
    await waitBeside(show, set, desk, 420 + attempt.number * 180);
    if (attempt.number === tries.length) return;
    await travel(show, set, capsule, set.path("back", desk), 380, { backwards: true });
  }
}

async function accept(show, set, capsule, { event, receiver, desk }, attempt, say) {
  capsule.paint("good");
  shake(set.pigeon(desk), HOP, 620);
  const end = set.path("route", desk).getPointAtLength(1e6);
  await tween(show, 320, (t) => {
    capsule.put("front", end.x - 5 * t, end.y - 14 * t, 90 - 92 * t);
  });
  say(attempt.number === 1 ? "accepted_first" : "accepted_later", { event, receiver, ...attempt });
}

async function fail(show, set, capsule, desk) {
  capsule.paint("spent");
  shake(set.pigeon(desk), FLINCH, 420);
  shake(set.mouth(desk), RATTLE, 360);
  if (desk === 1) shake(set.arm, SWING, 900);
  if (desk === 2) shake(set.neon, FLICKER, 500);
  await travel(show, set, capsule, set.path("back", desk), 460);
}

async function waitBeside(show, set, desk, duration) {
  const hand = set.hand(desk);
  await tween(show, still.matches ? 1400 : duration, (t) => {
    hand.style.transform = `rotate(${t * 360}deg)`;
  });
}

async function bury(show, set, capsule, desk) {
  await pause(show, 350);
  const open = (t) => { set.drawer.style.transform = `translateY(${t * 26}px)`; };
  await tween(show, 260, open);
  const path = set.path("grave", desk);
  const length = path.getTotalLength();
  await tween(show, 900, (t) => {
    const { x, y } = path.getPointAtLength(t * length);
    capsule.put("front", x, y, t * 500);
  }, fall);
  capsule.put("drawer", 2, -34, 80);
  await tween(show, 300, (t) => open(1 - t));
}

/** Fills a message. {Event} is the event with a capital letter. */
function tell(key, values = {}) {
  const { event = "" } = values;
  const all = { ...values, Event: event.charAt(0).toUpperCase() + event.slice(1) };
  return messages[key].replace(/\{(\w+)\}/g, (_, name) => all[name]);
}

// Pigeons do not like to be poked.
office.addEventListener("click", ({ target }) => shake(target.closest(".bird"), HOP, 620));

/* What is playing now. A new choice stops the old one. */

let current = new AbortController();

/** Resolves to true if the show reached its end, and to false if it was stopped. */
async function play(journeys) {
  current.abort();
  const show = new AbortController();
  current = show;
  const say = (key, values) => { bulletin.textContent = tell(key, values); };
  const runs = journeys.map(async (journey, order) => {
    await pause(show, 1 + order * 900);
    await perform(show, journey, say);
  });
  const results = await Promise.allSettled(runs);
  for (const { reason } of results) {
    if (reason && reason !== show.signal.reason) throw reason;
  }
  return !show.signal.aborted;
}

/* The slips. The table works alone; the script adds the replay. */

const slips = () => [...document.querySelectorAll("[data-journey]")];
const journeyOf = (slip) => JSON.parse(slip.dataset.journey);

function offerReplays() {
  for (const slip of slips()) {
    slip.querySelector(".play").hidden = journeyOf(slip).tries.length === 0;
  }
}

document.getElementById("slips").addEventListener("click", ({ target }) => {
  if (!target.closest(".play")) return;
  const slip = target.closest("[data-journey]");
  const journey = journeyOf(slip);
  slip.hidePopover();
  const { room, hand } = stage();
  const tall = room.matches(".tall");
  (tall ? hand(journey.desk) : office).scrollIntoView({ block: tall ? "center" : "start" });
  play([journey]);
});

offerReplays();

// The opening: the newest event travels to all three desks at once.
if (slips().length && !still.matches) {
  bulletin.setAttribute("aria-live", "off");
  play(slips().slice(0, 3).map(journeyOf)).then((finished) => {
    if (finished) bulletin.textContent = tell("finished");
    bulletin.removeAttribute("aria-live");
  });
}

/* The language. The plates are plain links. The script only adds the pigeon that
   carries the new plate: the page changes halfway through its flight, and the next
   page flies the rest. */

const plates = document.getElementById("plates");
const courier = document.getElementById("courier");
const CHANGE_AT = 1000;

function fly(name, from) {
  document.getElementById("carried").textContent = name;
  courier.classList.add("flying");
  const flight = courier.animate([
    { transform: "translate(105vw, 12svh) rotate(5deg)" },
    { transform: "translate(60vw, -2svh) rotate(-3deg)", offset: 0.4 },
    { transform: "translate(30vw, 5svh) rotate(2deg)", offset: 0.65 },
    { transform: "translate(-110%, -16svh) rotate(-6deg)" },
  ], 2100);
  flight.currentTime = from;
  flight.finished.then(() => courier.classList.remove("flying"));
}

plates.addEventListener("click", (event) => {
  const link = event.target.closest("a");
  if (!link || event.ctrlKey || event.metaKey || event.shiftKey) return;
  const here = link.hreflang === document.documentElement.lang;
  if (here || still.matches) return;
  event.preventDefault();
  fly(link.textContent, 0);
  setTimeout(() => {
    sessionStorage.setItem("courier", JSON.stringify({ name: link.textContent, top: scrollY }));
    location.assign(link.href);
  }, CHANGE_AT);
});

const arriving = JSON.parse(sessionStorage.getItem("courier"));
if (arriving) {
  sessionStorage.removeItem("courier");
  scrollTo({ top: arriving.top, behavior: "instant" });
  fly(arriving.name, CHANGE_AT);
  shake(stage().neon, FLICKER, 700);
  document.getElementById("said").textContent = tell("switched");
}
