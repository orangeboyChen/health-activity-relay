const find = (id) => document.getElementById(id);
let date = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });
const whole = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });
const kilometers = new Intl.NumberFormat(undefined, { minimumFractionDigits: 1, maximumFractionDigits: 1 });
const routePath = location.pathname.match(/^\/admin\/activities\/([^/]+)$/);
let selected = [];
let activityPage = 1;
let pendingList;
let pendingRoute;
let deletingActivities = false;
const activityCheckboxes = new Map();
const selectedActivityIDs = new Set();
let suggestions = new Map();

async function api(path, options) {
  const response = await fetch("/admin/api/" + path, options);
  if (!response.ok) throw new Error((await response.text()).trim() || "The request failed.");
  return response.status === 204 ? null : response.json();
}

function node(tag, value) {
  const result = document.createElement(tag);
  if (value !== undefined) result.textContent = value;
  return result;
}

function feedback(message, error = false) {
  const notice = find("notice");
  notice.hidden = !message;
  notice.textContent = message;
  notice.classList.toggle("error", error);
}

function action(control, handler) {
  return async (event) => {
    event.preventDefault();
    control.disabled = true;
    feedback("");
    try {
      await handler();
    } catch (error) {
      feedback(error.message, true);
    } finally {
      control.disabled = false;
    }
  };
}

async function passkey(register, token) {
  if (!window.PublicKeyCredential?.parseCreationOptionsFromJSON ||
      !window.PublicKeyCredential?.parseRequestOptionsFromJSON) {
    throw new Error("Open this page over HTTPS in an up-to-date browser.");
  }
  const operation = register ? "register" : "login";
  const begin = await api(operation + "/begin", {
    method: "POST",
    headers: token ? { "X-Bootstrap-Token": token } : {},
  });
  const publicKey = register
    ? PublicKeyCredential.parseCreationOptionsFromJSON(begin.publicKey)
    : PublicKeyCredential.parseRequestOptionsFromJSON(begin.publicKey);
  const credential = register
    ? await navigator.credentials.create({ publicKey })
    : await navigator.credentials.get({ publicKey });
  if (!credential) throw new Error("No passkey was selected.");
  await api(operation + "/finish", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(credential),
  });
  find("token").value = "";
  await start();
}

function summary(item) {
  return date.format(new Date(item.date)) + " · " + kilometers.format(item.distanceKm) + " km";
}

const activityKinds = {
  run: "Running", hike: "Hiking", walk: "Walking", ride: "Outdoor cycling", indoor_walk: "Indoor walking",
  treadmill: "Treadmill", volleyball: "Volleyball", swim: "Swimming", strength: "Strength",
  yoga: "Yoga", elliptical: "Elliptical", stair: "Stair climbing",
};

function selectOptions(select, values, placeholder, label = value => value) {
  const current = select.value;
  const next = values.map(String);
  if (current && !next.includes(current)) next.push(current);
  select.replaceChildren(new Option(placeholder, ""), ...next.map(value => new Option(label(value), value)));
  select.value = current;
}

function activityQuery() {
  return new URLSearchParams({
    page: activityPage,
    status: find("filter").value,
    kind: find("kind-filter").value,
    year: find("year-filter").value,
    source: find("source-filter").value,
  });
}

function saveFilters() {
  const url = new URL(location.href);
  for (const [key, value] of activityQuery()) {
    if (!value || (key === "status" && value === "active") || (key === "page" && value === "1")) {
      url.searchParams.delete(key);
    } else {
      url.searchParams.set(key, value);
    }
  }
  history.replaceState(history.state, "", url);
}

function restoreFilters() {
  const query = new URLSearchParams(location.search);
  const status = query.get("status");
  if (["active", "hidden", "deleted", "all"].includes(status)) find("filter").value = status;
  const source = query.get("source");
  if (source === "health" || source === "tcx") find("source-filter").value = source;
  const kind = query.get("kind");
  if (kind && Object.hasOwn(activityKinds, kind)) {
    const select = find("kind-filter");
    select.add(new Option(activityKinds[kind], kind));
    select.value = kind;
  }
  const year = Number(query.get("year"));
  if (Number.isInteger(year) && year >= 1 && year <= 9999) {
    const select = find("year-filter");
    select.add(new Option(String(year), String(year)));
    select.value = String(year);
  }
  const page = Number(query.get("page"));
  if (Number.isInteger(page) && page >= 1 && page <= 2147483647) activityPage = page;
}

function updateSelection() {
  const count = selectedActivityIDs.size;
  const total = activityCheckboxes.size;
  find("bulk-actions").hidden = total === 0;
  find("select-page").checked = total > 0 && count === total;
  find("select-page").indeterminate = count > 0 && count < total;
  find("select-page").disabled = deletingActivities;
  find("delete-selected").disabled = count === 0 || deletingActivities;
  find("selection-count").textContent = count ? whole.format(count) + " selected" : "";
  for (const checkbox of activityCheckboxes.values()) checkbox.disabled = deletingActivities;
}

function clearSelection() {
  for (const checkbox of activityCheckboxes.values()) {
    checkbox.checked = false;
    checkbox.disabled = true;
  }
  activityCheckboxes.clear();
  selectedActivityIDs.clear();
  updateSelection();
}

async function deleteActivities(ids) {
  if (!ids.length || deletingActivities) return;
  const count = ids.length;
  const prompt = count === 1
    ? "Delete this activity? You can restore it from Deleted."
    : "Delete " + whole.format(count) + " selected activities? You can restore them from Deleted.";
  if (!window.confirm(prompt)) return;
  deletingActivities = true;
  updateSelection();
  try {
    await api("activities/bulk-delete", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ids }),
    });
    await loadActivities();
    feedback(count === 1 ? "Activity deleted." : whole.format(count) + " activities deleted.");
  } finally {
    deletingActivities = false;
    updateSelection();
  }
}

find("select-page").onchange = (event) => {
  selectedActivityIDs.clear();
  for (const [id, checkbox] of activityCheckboxes) {
    checkbox.checked = event.target.checked;
    if (checkbox.checked) selectedActivityIDs.add(id);
  }
  updateSelection();
};
find("delete-selected").onclick = () => {
  deleteActivities([...selectedActivityIDs]).catch(error => feedback(error.message, true));
};

const tcxKinds = {
  run: "Outdoor running", walk: "Outdoor walking", hike: "Hiking",
};

function activityTypeEditor(item, path) {
  const editor = node("div");
  editor.className = "activity-type-editor";
  const label = node("label", "Activity type");
  const select = node("select");
  select.setAttribute("aria-label", "Activity type for " + item.title);
  if (!Object.hasOwn(tcxKinds, item.kind)) {
    const current = new Option(activityKinds[item.kind] ?? item.kind, item.kind);
    current.disabled = true;
    select.append(current);
  }
  for (const [kind, text] of Object.entries(tcxKinds)) select.add(new Option(text, kind));
  select.value = item.kind;
  label.append(select);
  const save = node("button", "Save type");
  save.disabled = true;
  select.onchange = () => { save.disabled = select.value === item.kind; };
  save.onclick = action(save, async () => {
    await api(path + "/kind", {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ kind: select.value }),
    });
    feedback("Activity type updated.");
    await loadActivities();
  });
  editor.append(label, save);
  return editor;
}

function renderPagination(page) {
  find("pagination").hidden = page.total === 0;
  if (!page.total) return;
  const first = (page.page - 1) * page.limit + 1;
  const last = first + page.items.length - 1;
  find("page-range").textContent = whole.format(first) + "–" + whole.format(last)
    + " of " + whole.format(page.total) + " activities";
  find("previous-page").disabled = page.page <= 1;
  find("next-page").disabled = page.page >= page.pages;
  find("page-number").max = page.pages;
  find("page-number").value = page.page;
  const visiblePages = [...new Set([1, page.page - 1, page.page, page.page + 1, page.pages])]
    .filter(number => number >= 1 && number <= page.pages)
    .sort((a, b) => a - b);
  const numbers = find("page-numbers");
  numbers.replaceChildren();
  for (const [index, number] of visiblePages.entries()) {
    if (index && number > visiblePages[index - 1] + 1) {
      const gap = node("span", "…");
      gap.setAttribute("aria-hidden", "true");
      numbers.append(gap);
    }
    const button = node("button", whole.format(number));
    button.setAttribute("aria-label", "Page " + whole.format(number));
    if (number === page.page) {
      button.setAttribute("aria-current", "page");
      button.disabled = true;
    }
    button.onclick = () => { void navigateActivityPage(number); };
    numbers.append(button);
  }
}

function renderActivities(page) {
  const visible = page.items;
  const filtered = find("kind-filter").value || find("year-filter").value || find("source-filter").value;
  find("empty").hidden = visible.length > 0;
  const emptyStatus = { deleted: "No deleted activities.", hidden: "No hidden activities." };
  find("empty").textContent = filtered ? "No activities match these filters."
    : emptyStatus[find("filter").value] ?? "No activities to show.";
  renderPagination(page);
  find("activities").replaceChildren(...visible.map((item) => {
    const row = node("article");
    row.className = "row activity-row";
    const sources = node("div");
    const uniqueFiles = new Map(item.sources.map((source) => [source.file, source.type]));
    for (const [id, type] of uniqueFiles) {
      if (sources.childElementCount) sources.append(node("small", " · "));
      const link = node("a", type === "tcx" ? "Joyrun TCX" : "Apple Health JSON");
      link.href = "api/files/" + encodeURIComponent(id);
      sources.append(link);
    }
    const title = node("div");
    title.className = "activity-title";
    if (!item.deleted) {
      const checkbox = node("input");
      checkbox.type = "checkbox";
      checkbox.setAttribute("aria-label", "Select " + item.title);
      checkbox.onchange = () => {
        if (checkbox.checked) selectedActivityIDs.add(item.id);
        else selectedActivityIDs.delete(item.id);
        updateSelection();
      };
      activityCheckboxes.set(item.id, checkbox);
      title.append(checkbox);
    }
    const heading = node("strong");
    if (item.hasRoute) {
      const link = node("a", item.title);
      link.href = "/admin/activities/" + encodeURIComponent(item.id) + location.search;
      heading.append(link);
    } else {
      heading.textContent = item.title;
    }
    title.append(heading);
    if (item.hidden && !item.deleted) title.append(node("small", "Hidden"));

    const actions = node("div");
    actions.className = "actions activity-actions";
    const path = "activities/" + encodeURIComponent(item.id);
    const state = node("button", item.deleted ? "Restore" : item.hidden ? "Show" : "Hide");
    state.onclick = action(state, async () => {
      const command = item.deleted ? "restore" : item.hidden ? "show" : "hide";
      await api(path + "/" + command, { method: "POST" });
      await loadActivities();
    });
    actions.append(state);
    if (!item.deleted) {
      const remove = node("button", "Delete");
      remove.className = "danger";
      remove.onclick = action(remove, () => deleteActivities([item.id]));
      actions.append(remove);
    }
    row.append(title, node("small", summary(item)), sources, actions);
    if (!item.deleted && [...uniqueFiles.values()].includes("tcx")) {
      row.append(activityTypeEditor(item, path));
    }
    return row;
  }));
  updateSelection();
}

async function loadActivities() {
  clearSelection();
  pendingList?.abort();
  pendingList = new AbortController();
  const signal = pendingList.signal;
  try {
    const page = await api("activities?" + activityQuery(), { signal });
    if (signal.aborted) return;
    activityPage = page.page;
    date = new Intl.DateTimeFormat(undefined, {
      dateStyle: "medium", timeStyle: "short", timeZone: page.timeZone,
    });
    selectOptions(find("kind-filter"), page.kinds, "All types", kind => activityKinds[kind] || kind);
    selectOptions(find("year-filter"), page.years, "All years");
    saveFilters();
    renderActivities(page);
  } catch (error) {
    if (!signal.aborted) throw error;
  }
}

function drawRoute(route) {
  const width = 800;
  const height = 480;
  const margin = 30;
  const radians = Math.PI / 180;
  let west = Infinity, east = -Infinity, north = Infinity, south = -Infinity;
  let longitude = route[0][0];
  let previous = longitude;
  const points = route.map(([lng, lat]) => {
    // Unwrap the route locally when it crosses the antimeridian.
    longitude += ((lng - previous + 540) % 360) - 180;
    previous = lng;
    const x = longitude * radians;
    const clamped = Math.max(-85.0511, Math.min(85.0511, lat));
    const y = -Math.asinh(Math.tan(clamped * radians));
    west = Math.min(west, x);
    east = Math.max(east, x);
    north = Math.min(north, y);
    south = Math.max(south, y);
    return [x, y];
  });
  const maxScale = 256 * 2 ** 18 / (2 * Math.PI);
  const scale = Math.min((width - 2 * margin) / (east - west), (height - 2 * margin) / (south - north), maxScale);
  const centerX = (west + east) / 2;
  const centerY = (north + south) / 2;
  const screenX = x => width / 2 + (x - centerX) * scale;
  const screenY = y => height / 2 + (y - centerY) * scale;
  const screen = points.map(([x, y]) => [
    screenX(x).toFixed(2),
    screenY(y).toFixed(2),
  ]);
  const displayScale = Math.min(1, find("route-detail").clientWidth / width);
  const zoom = Math.max(0, Math.floor(Math.log2(scale * displayScale * 2 * Math.PI / 256)));
  const tileCount = 2 ** zoom;
  const tileAngle = 2 * Math.PI / tileCount;
  const tileSize = tileAngle * scale;
  const firstTile = (center, size) => Math.floor((center - size / (2 * scale) + Math.PI) / tileAngle);
  const lastTile = (center, size) => Math.ceil((center + size / (2 * scale) + Math.PI) / tileAngle);
  const tiles = document.createDocumentFragment();
  for (let x = firstTile(centerX, width); x < lastTile(centerX, width); x++) {
    const column = ((x % tileCount) + tileCount) % tileCount;
    for (let y = Math.max(0, firstTile(centerY, height)); y < Math.min(tileCount, lastTile(centerY, height)); y++) {
      const tile = document.createElementNS("http://www.w3.org/2000/svg", "image");
      tile.setAttribute("href", `https://tile.openstreetmap.org/${zoom}/${column}/${y}.png`);
      tile.setAttribute("x", screenX(x * tileAngle - Math.PI));
      tile.setAttribute("y", screenY(y * tileAngle - Math.PI));
      tile.setAttribute("width", tileSize);
      tile.setAttribute("height", tileSize);
      tiles.append(tile);
    }
  }
  find("route-tiles").replaceChildren(tiles);
  find("route-line").setAttribute("d", "M" + screen.map(point => point.join(",")).join("L"));
  for (const [name, [x, y]] of [["route-start", screen[0]], ["route-finish", screen.at(-1)]]) {
    find(name).setAttribute("cx", x);
    find(name).setAttribute("cy", y);
  }
}

async function loadRoute(signal) {
  let result;
  try {
    result = await api("activities/" + routePath[1] + "/route", { signal });
  } catch (error) {
    if (signal.aborted) return;
    throw error;
  }
  if (signal.aborted) return;
  const { activity, timeZone } = result;
  date = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short", timeZone });
  const metrics = [summary(activity), whole.format(activity.durationMinutes) + " min"];
  if (Number.isFinite(activity.ascentMeters)) metrics.push(whole.format(activity.ascentMeters) + " m ascent");
  find("route-title").textContent = activity.title;
  find("route-summary").textContent = metrics.join(" · ");
  drawRoute(activity.route);
  find("route-content").hidden = false;
}

function renderPreview(preview) {
  suggestions = new Map();
  find("problems").replaceChildren(...preview.problems.map((problem) =>
    node("li", problem.name + " — " + problem.message)
  ));
  find("incoming").replaceChildren(...preview.activities.map((item) => {
    const row = node("div");
    row.className = "row";
    row.append(node("strong", item.name), node("small", summary(item.activity)));
    if (item.duplicate) {
      row.append(node("small", "Already included"));
    } else if (item.sameStart) {
      row.append(node("small", "Same start time. File will be attached to " + summary(item.sameStart) + "."));
    } else if (item.matches?.length) {
      const label = node("label", "Possible duplicate");
      const select = node("select");
      select.append(new Option("Import separately", ""));
      for (const match of item.matches) {
        select.append(new Option("Merge with " + summary(match), match.id));
      }
      suggestions.set(item.key, select);
      label.append(select);
      row.append(label);
    } else {
      row.append(node("small", "Ready to import"));
    }
    return row;
  }));
  find("commit").hidden = !preview.activities.some((item) => !item.duplicate);
  find("preview").hidden = false;
  find("preview").scrollIntoView({ block: "nearest" });
}

function formData(files, merges) {
  const data = new FormData();
  for (const file of files) data.append("files", file);
  if (merges) data.append("merges", JSON.stringify(merges));
  return data;
}

function selectFiles(files) {
  selected = Array.from(files);
  find("preview").hidden = true;
  find("drop").firstChild.textContent = selected.length
    ? whole.format(selected.length) + (selected.length === 1 ? " file selected " : " files selected ")
    : "Drop files or choose files";
}

find("files").onchange = (event) => selectFiles(event.target.files);
find("drop").ondragover = (event) => event.preventDefault();
find("drop").ondrop = (event) => {
  event.preventDefault();
  selectFiles(event.dataTransfer.files);
};
find("upload").onsubmit = action(find("preview-button"), async () => {
  if (!selected.length) throw new Error("Choose TCX or ZIP files first.");
  renderPreview(await api("import/preview", { method: "POST", body: formData(selected) }));
});
find("commit").onclick = action(find("commit"), async () => {
  const merges = Object.fromEntries(Array.from(suggestions)
    .filter(([, select]) => select.value)
    .map(([key, select]) => [key, select.value]));
  const job = await api("import", { method: "POST", body: formData(selected, merges) });
  selectFiles([]);
  find("files").value = "";
  feedback("Import queued.");
  for (;;) {
    await new Promise(resolve => setTimeout(resolve, 1000));
    const status = await api("import/" + encodeURIComponent(job.id));
    if (status.state === "pending") continue;
    if (status.state === "failed") throw new Error(status.message || "Import failed.");
    feedback("Import complete.");
    await loadActivities();
    break;
  }
});
find("cancel").onclick = () => { find("preview").hidden = true; };
for (const field of ["filter", "year-filter", "kind-filter", "source-filter"]) {
  find(field).onchange = () => {
    activityPage = 1;
    saveFilters();
    loadActivities().catch(error => feedback(error.message, true));
  };
}
for (const [id, delta] of [["previous-page", -1], ["next-page", 1]]) {
  find(id).onclick = () => { void navigateActivityPage(activityPage + delta); };
}
find("page-jump").onsubmit = (event) => {
  event.preventDefault();
  void navigateActivityPage(find("page-number").valueAsNumber);
};

async function navigateActivityPage(page) {
  if (!Number.isInteger(page) || page < 1 || page > Number(find("page-number").max) || page === activityPage) return;
  const previous = activityPage;
  activityPage = page;
  saveFilters();
  try {
    await loadActivities();
  } catch (error) {
    activityPage = previous;
    find("page-number").value = previous;
    saveFilters();
    feedback(error.message, true);
  }
}
find("enroll").onsubmit = action(find("enroll").querySelector("button"), () => passkey(true, find("token").value));
find("login").onclick = action(find("login"), () => passkey(false));
find("add-key").onclick = action(find("add-key"), () => passkey(true));
find("logout").onclick = action(find("logout"), async () => {
  await api("logout", { method: "POST" });
  await start();
});

async function start() {
  pendingRoute?.abort();
  pendingRoute = new AbortController();
  const signal = pendingRoute.signal;
  const status = await api("status");
  if (signal.aborted) return;
  find("session").hidden = !status.signedIn;
  find("logout").hidden = !status.enrolled;
  find("workspace").hidden = !status.signedIn;
  find("auth").hidden = status.signedIn;
  find("enroll").hidden = !status.canBootstrap || status.enrolled;
  find("login").hidden = !status.enrolled;
  find("activity-list").hidden = Boolean(routePath);
  find("route-detail").hidden = !routePath || !status.signedIn;
  find("route-content").hidden = true;
  if (!status.signedIn) {
    find("route-tiles").replaceChildren();
    find("route-line").removeAttribute("d");
  }
  if (status.signedIn) {
    if (routePath) await loadRoute(signal);
    else await loadActivities();
  }
  else if (!status.enrolled && !status.canBootstrap) feedback("Set an administrator setup token to enroll the first passkey.", true);
}
if (routePath) find("back-to-activities").href = "/admin/" + location.search;
else restoreFilters();
start().catch((error) => feedback(error.message, true));
