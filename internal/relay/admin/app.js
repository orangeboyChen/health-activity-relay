const find = (id) => document.getElementById(id);
let date = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });
const distance = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 });
let selected = [];
let activityPage = 1;
let pendingList;
let deletingActivities = false;
const activityCheckboxes = new Map();
const selectedActivityIDs = new Set();
let suggestions = new Map();

async function api(path, options) {
  const response = await fetch("api/" + path, options);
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
  return date.format(new Date(item.date)) + " · " + distance.format(item.distanceKm) + " km";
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
  find("selection-count").textContent = count ? distance.format(count) + " selected" : "";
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
    : "Delete " + distance.format(count) + " selected activities? You can restore them from Deleted.";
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
    feedback(count === 1 ? "Activity deleted." : distance.format(count) + " activities deleted.");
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

function renderActivities(page) {
  const visible = page.items;
  const filtered = find("kind-filter").value || find("year-filter").value;
  find("empty").hidden = visible.length > 0;
  const emptyStatus = { deleted: "No deleted activities.", hidden: "No hidden activities." };
  find("empty").textContent = filtered ? "No activities match these filters."
    : emptyStatus[find("filter").value] ?? "No activities to show.";
  find("pagination").hidden = page.total === 0;
  if (page.total) {
    const first = (page.page - 1) * page.limit + 1;
    const last = first + visible.length - 1;
    find("page-range").textContent = distance.format(first) + "–" + distance.format(last)
      + " of " + distance.format(page.total) + " activities";
  }
  find("previous-page").disabled = page.page <= 1;
  find("next-page").disabled = page.page >= page.pages;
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
    title.append(node("strong", item.title));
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
    renderActivities(page);
    saveFilters();
  } catch (error) {
    if (!signal.aborted) throw error;
  }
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
    ? distance.format(selected.length) + (selected.length === 1 ? " file selected " : " files selected ")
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
for (const field of ["filter", "year-filter", "kind-filter"]) {
  find(field).onchange = () => {
    activityPage = 1;
    saveFilters();
    loadActivities().catch(error => feedback(error.message, true));
  };
}
for (const [id, delta] of [["previous-page", -1], ["next-page", 1]]) {
  const button = find(id);
  button.onclick = async () => {
    const previous = activityPage;
    activityPage += delta;
    saveFilters();
    try {
      await loadActivities();
    } catch (error) {
      activityPage = previous;
      saveFilters();
      feedback(error.message, true);
    }
  };
}
find("enroll").onsubmit = action(find("enroll").querySelector("button"), () => passkey(true, find("token").value));
find("login").onclick = action(find("login"), () => passkey(false));
find("add-key").onclick = action(find("add-key"), () => passkey(true));
find("logout").onclick = action(find("logout"), async () => {
  await api("logout", { method: "POST" });
  await start();
});

async function start() {
  const status = await api("status");
  find("session").hidden = !status.signedIn;
  find("logout").hidden = !status.enrolled;
  find("workspace").hidden = !status.signedIn;
  find("auth").hidden = status.signedIn;
  find("enroll").hidden = !status.canBootstrap || status.enrolled;
  find("login").hidden = !status.enrolled;
  if (status.signedIn) await loadActivities();
  else if (!status.enrolled && !status.canBootstrap) feedback("Set an administrator setup token to enroll the first passkey.", true);
}
restoreFilters();
start().catch((error) => feedback(error.message, true));
