"use strict";

const POLL_MS = 1000;
const OPEN = ["created", "held"];
const ENDED = ["confirmed", "failed", "expired", "cancelled"];
const LABELS = {
  created: "Choosing seats", held: "Seats on hold", paying: "Paying",
  confirmed: "Confirmed", failed: "Payment failed", expired: "Expired", cancelled: "Cancelled",
};

const $ = (id) => document.getElementById(id);

let flights = [];
let order = null;
let clockOffset = 0; // server time minus browser time, in milliseconds
let busy = false;    // a change is being sent
let version = 0;     // grows with every change, so that older replies can be dropped
let visit = 0;       // grows with every page opened, even if it is the same order again
let pollTimer;

async function api(method, path, body) {
  let response;
  try {
    response = await fetch("/api" + path, {
      method,
      headers: body ? { "Content-Type": "application/json" } : {},
      body: body && JSON.stringify(body),
    });
  } catch {
    throw new Error("Cannot reach the server. Check your connection.");
  }

  const data = await response.json().catch(() => ({}));

  if (!response.ok) {
    const error = new Error(data.error?.message ?? "Something went wrong.");
    error.code = data.error?.code;
    error.seats = data.error?.seats;

    throw error;
  }

  return data;
}

function showAlert(message) {
  $("alert").textContent = message ?? "";
  $("alert").hidden = !message;
}

const dollars = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
const dateAndTime = new Intl.DateTimeFormat("en-GB", { dateStyle: "medium", timeStyle: "short", timeZone: "UTC" });

const money = (cents) => dollars.format(cents / 100);
const when = (iso) => dateAndTime.format(new Date(iso));

function setOrder(next) {
  clockOffset = Date.parse(next.serverTime) - Date.now();
  order = next;
  renderOrder();
}

// change sends one change at a time and shows its result, unless the customer has
// moved to another page by then. That page has its own busy and version.
async function change(send) {
  if (busy) return;

  const started = visit;
  const left = () => visit !== started;

  busy = true;
  version++;
  showAlert();
  renderOrder();

  try {
    const next = await send();

    if (!left()) setOrder(next);
  } catch (error) {
    const beaten = error.code === "SeatsUnavailable" && error.seats;
    const message = beaten
      ? `Someone else just took ${error.seats.join(", ")}. Your seats have not changed.`
      : error.message;

    if (!left()) showAlert(message);
  }

  if (left()) return;

  version++;
  busy = false;
  poll();
}

// poll refreshes the order and the seat map, then schedules the next round
// unless the order has ended.
async function poll() {
  clearTimeout(pollTimer);
  if (!order) return;

  const { orderId, flightId } = order;
  const asked = version;

  try {
    const nextOrder = await api("GET", `/orders/${orderId}`);
    const seats = await api("GET", `/flights/${flightId}/seats`);
    if (asked !== version || order?.orderId !== orderId) return;

    setOrder(nextOrder);
    renderSeats(seats);
    if ($("alert").dataset.connection) showConnection(true);
  } catch (error) {
    if (asked !== version) return;

    showConnection(false, error.message);
  }

  if (!ENDED.includes(order.status)) {
    clearTimeout(pollTimer);
    pollTimer = setTimeout(poll, POLL_MS);
  }
}

function showConnection(ok, message) {
  if (ok) {
    delete $("alert").dataset.connection;
    showAlert();
  } else {
    $("alert").dataset.connection = "lost";
    showAlert(`${message} Retrying.`);
  }
}

// loadFlights redraws the list only if it changed, so as not to pull a button
// from under the customer's mouse or keyboard.
async function loadFlights() {
  const next = await api("GET", "/flights");
  const unchanged = JSON.stringify(next) === JSON.stringify(flights);
  if (unchanged) return;

  flights = next;
  renderFlights();
}

function flightPart(className, text) {
  const span = document.createElement("span");
  span.className = className;
  span.textContent = text;

  return span;
}

async function openFlight(flight, button) {
  button.disabled = true;
  showAlert();

  try {
    const { orderId } = await api("POST", "/orders", { flightId: flight.id });
    const address = "#" + encodeURIComponent(flight.id);

    history.pushState({ orderId }, "", address);
    route();
  } catch (error) {
    showAlert(error.message);
  } finally {
    button.disabled = false;
  }
}

function flightItem(flight) {
  const departure = when(flight.departure);
  const seatPrices = flight.cabins.map((cabin) => cabin.seatPriceCents);
  const lowestPrice = money(Math.min(...seatPrices));

  const button = document.createElement("button");
  button.textContent = "Choose seats";
  button.dataset.flight = flight.id;
  button.setAttribute("aria-label", `Choose seats to ${flight.to}, ${flight.number}, ${departure}`);
  button.addEventListener("click", () => openFlight(flight, button));

  const item = document.createElement("li");
  item.append(
    flightPart("route", `${flight.from} to ${flight.to}`),
    flightPart("when", `${flight.number}, ${departure}`),
    flightPart("price", `Seats from ${lowestPrice}`),
    button,
  );

  return item;
}

function renderFlights() {
  const items = flights.map(flightItem);

  $("flight-list").replaceChildren(...items);
}

function cabinOf(seatId) {
  const row = parseInt(seatId, 10);
  const cabin = order.fares.cabins.find(({ firstRow, lastRow }) => firstRow <= row && row <= lastRow);

  return cabin;
}

// buildSeats draws the map once. After that, only the seats' states change.
function buildSeats(map, seats) {
  let current;

  seats.forEach((seat, i) => {
    const cabin = cabinOf(seat.id);
    if (cabin && cabin !== current) {
      const heading = document.createElement("span");
      heading.className = "cabin-name";
      heading.textContent = `${cabin.name}, ${money(cabin.seatPriceCents)}`;

      map.append(heading);
      current = cabin;
    }

    if (i % 6 === 3) {
      const row = document.createElement("span");
      row.className = "row";
      row.textContent = parseInt(seat.id, 10);

      map.append(row);
    }

    const button = document.createElement("button");
    button.type = "button";
    button.dataset.id = seat.id;
    button.textContent = seat.id;
    button.addEventListener("click", () => toggleSeat(button));

    map.append(button);
  });
}

function renderSeats(seats) {
  const map = $("seats");
  if (map.children.length === 0) buildSeats(map, seats);

  for (const seat of seats) {
    const button = map.querySelector(`[data-id="${seat.id}"]`);
    button.dataset.status = seat.status;
  }

  paintSeats();
}

function seatLabel(seatId, status) {
  const state = { mine: "yours", held: "on hold", sold: "sold" }[status] ?? "free";
  const cabin = cabinOf(seatId);
  const price = cabin ? [cabin.name, money(cabin.seatPriceCents)] : [];
  const label = [seatId, state, ...price].join(", ");

  return label;
}

function paintSeats() {
  const canChange = OPEN.includes(order.status) && !busy;

  for (const button of $("seats").querySelectorAll("button")) {
    const mine = order.seats.includes(button.dataset.id);
    // A held seat that is not in our order belongs to someone else, or to us a
    // moment ago; the next poll tells.
    const status = mine ? "mine" : button.dataset.status;
    const clickable = canChange && (mine || status === "available");

    button.className = `seat ${status}`;
    button.setAttribute("aria-pressed", mine);
    // Not the disabled attribute, which would drop keyboard focus on every change.
    button.setAttribute("aria-disabled", !clickable);
    button.setAttribute("aria-label", seatLabel(button.dataset.id, status));
  }
}

function toggleSeat(button) {
  if (button.getAttribute("aria-disabled") === "true") return;

  const id = button.dataset.id;
  const mine = order.seats.includes(id);
  const seats = mine ? order.seats.filter((seat) => seat !== id) : [...order.seats, id];

  button.dataset.status = "available"; // if we just gave it back
  change(() => api("PUT", `/orders/${order.orderId}/seats`, { seats }));
}

function bagButton(bag, step, sign, verb) {
  const button = document.createElement("button");
  button.type = "button";
  button.dataset.bag = bag.id;
  button.dataset.step = step;
  button.textContent = sign;
  button.setAttribute("aria-label", `${verb} ${bag.name}`);

  button.addEventListener("click", () => {
    if (button.getAttribute("aria-disabled") === "true") return;

    const count = order.bags[bag.id] ?? 0;
    const bags = { ...order.bags, [bag.id]: count + step };

    change(() => api("PUT", `/orders/${order.orderId}/bags`, { bags }));
  });

  return button;
}

function bagItem(bag) {
  const name = document.createElement("span");
  name.textContent = `${bag.name}, ${money(bag.priceCents)}`;

  const count = document.createElement("output");
  count.dataset.bag = bag.id;

  const remove = bagButton(bag, -1, "\u2212", "Remove");
  const add = bagButton(bag, 1, "+", "Add");

  const item = document.createElement("li");
  item.append(name, remove, count, add);

  return item;
}

function renderBags() {
  const list = $("bag-list");
  const { bags } = order.fares;
  if (list.children.length === 0) list.append(...bags.map(bagItem));

  const canChange = order.status === "held" && !busy;

  for (const bag of bags) {
    const id = CSS.escape(bag.id);
    const output = list.querySelector(`output[data-bag="${id}"]`);
    const remove = list.querySelector(`button[data-bag="${id}"][data-step="-1"]`);
    const add = list.querySelector(`button[data-bag="${id}"][data-step="1"]`);

    const count = order.bags[bag.id] ?? 0;
    const limit = bag.maxPerSeat * order.seats.length;

    output.textContent = count;
    // Not the disabled attribute, which would drop keyboard focus.
    remove.setAttribute("aria-disabled", !(canChange && count > 0));
    add.setAttribute("aria-disabled", !(canChange && count < limit));
  }

  const open = OPEN.includes(order.status);
  const chosen = bags.filter((bag) => order.bags[bag.id]);
  const chosenText = chosen.map((bag) => `${order.bags[bag.id]} × ${bag.name}`).join("; ");

  $("bags").hidden = !open || bags.length === 0;
  $("bags-row").hidden = open || chosen.length === 0;
  $("chosen-bags").textContent = chosenText;
}

function renderOrder() {
  const open = OPEN.includes(order.status);
  const ended = ENDED.includes(order.status);

  $("order").dataset.status = order.status;
  $("status").textContent = LABELS[order.status];
  $("message").textContent = order.message;
  $("chosen").textContent = order.seats.join(", ") || "None";
  $("total").textContent = money(order.totalCents);
  $("order-id").textContent = order.orderId;

  $("attempt-row").hidden = order.paymentAttempt === 0;
  $("attempt").textContent = `${order.paymentAttempt} of ${order.maxPaymentAttempts}`;

  $("payment").hidden = !open;
  $("pay").disabled = busy || order.status !== "held";
  $("again").hidden = !ended;

  renderTimer();
  renderBags();
  paintSeats();
}

function clockText(seconds) {
  const twoDigits = (n) => String(n).padStart(2, "0");
  const minutes = Math.floor(seconds / 60);
  const text = `${twoDigits(minutes)}:${twoDigits(seconds % 60)}`;

  return text;
}

function renderTimer() {
  if (!order) return;

  const timer = $("timer");
  const running = Boolean(order.expiresAt);
  const serverNow = Date.now() + clockOffset;
  const left = Date.parse(order.expiresAt) - serverNow; // only if running
  const seconds = Math.max(0, Math.ceil(left / 1000));

  timer.hidden = ENDED.includes(order.status);
  timer.textContent = running ? clockText(seconds) : "--:--";
  timer.classList.toggle("urgent", running && seconds <= 60);

  $("timer-label").textContent = {
    created: "The timer starts with your first seat",
    held: "Your seats are held for",
    paying: "Timer stopped. Your seats stay yours while you pay",
  }[order.status] ?? "";
}

function flightInAddress() {
  const text = location.hash.slice(1);

  try {
    return decodeURIComponent(text);
  } catch {
    return text; // not something this page wrote
  }
}

// The address has the flight's ID, so a link to it can be shared. Not its number,
// which flies on many days. The order is kept in the history entry, where reload,
// back and forward find it but links do not.
async function route() {
  clearTimeout(pollTimer);
  visit++;
  version++;
  busy = false;
  order = null;
  showAlert();

  const flightId = flightInAddress();
  const orderId = history.state?.orderId;
  const asked = version;

  $("booking").hidden = true;
  $("flights").hidden = Boolean(flightId);

  if (!flightId) {
    try {
      await loadFlights();
    } catch (error) {
      if (asked === version) showAlert(error.message);
    }

    return;
  }

  try {
    const found = orderId
      ? await api("GET", `/orders/${encodeURIComponent(orderId)}`)
      : await api("POST", "/orders", { flightId }); // someone followed a link
    if (asked !== version) return;

    history.replaceState({ orderId: found.orderId }, "");

    const findFlight = () => flights.find((flight) => flight.id === found.flightId);
    if (!findFlight()) await loadFlights().catch(() => {}); // the order works without them
    if (asked !== version) return;

    showBooking(found, findFlight());
  } catch (error) {
    if (asked !== version) return;

    // This browser cannot open the order, now or later, so forget it.
    if (error.code === "OrderNotFound") history.replaceState(null, "", location.pathname);

    $("flights").hidden = false;
    showAlert(error.message);
    loadFlights().catch(() => {});
  }
}

// showBooking opens the page of an order. There is no flight if it is no longer
// on sale.
function showBooking(found, flight) {
  $("route").textContent = flight ? `${flight.from} to ${flight.to}` : `Flight ${found.flightNumber}`;
  $("departure").textContent = flight ? `${flight.number}, ${when(flight.departure)}` : "";

  $("seats").replaceChildren();
  $("bag-list").replaceChildren();
  $("payment").reset();

  setOrder(found);
  $("booking").hidden = false;
  poll();
}

$("payment").addEventListener("submit", (event) => {
  event.preventDefault();

  const code = $("code").value;

  change(() => api("POST", `/orders/${order.orderId}/payment`, { code }));
});
$("again").addEventListener("click", () => { location.hash = ""; });
$("home").addEventListener("click", (event) => { event.preventDefault(); location.hash = ""; });
window.addEventListener("popstate", route); // back, forward, and a new address
setInterval(renderTimer, 250);

route();
