const find = (id) => document.getElementById(id);
let date = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });
const distance = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 });
let selected = [];
let activityPage = 1;
let pendingList;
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
  run: "Running", hike: "Hiking", walk: "Walking", indoor_walk: "Indoor walking",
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

function renderActivities(page) {
  const visible = page.items;
  const filtered = find("kind-filter").value || find("year-filter").value;
  find("empty").hidden = visible.length > 0;
  find("empty").textContent = filtered ? "No activities match these filters."
    : find("filter").value === "deleted" ? "No deleted activities." : "No activities to show.";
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
    row.className = "row";
    const sources = node("div");
    const uniqueFiles = new Map(item.sources.map((source) => [source.file, source.type]));
    for (const [id, type] of uniqueFiles) {
      if (sources.childElementCount) sources.append(node("small", " · "));
      const link = node("a", type === "tcx" ? "Joyrun TCX" : "Apple Health JSON");
      link.href = "api/files/" + encodeURIComponent(id);
      sources.append(link);
    }
    const button = node("button", item.deleted ? "Restore" : "Delete");
    button.onclick = action(button, async () => {
      const url = "activities/" + encodeURIComponent(item.id);
      await api(item.deleted ? url + "/restore" : url, {
        method: item.deleted ? "POST" : "DELETE",
      });
      await loadActivities();
    });
    row.append(node("strong", item.title), node("small", summary(item)), sources, button);
    return row;
  }));
}

async function loadActivities() {
  pendingList?.abort();
  pendingList = new AbortController();
  const signal = pendingList.signal;
  const query = new URLSearchParams({
    page: activityPage,
    status: find("filter").value,
    kind: find("kind-filter").value,
    year: find("year-filter").value,
  });
  try {
    const page = await api("activities?" + query, { signal });
    if (signal.aborted) return;
    activityPage = page.page;
    date = new Intl.DateTimeFormat(undefined, {
      dateStyle: "medium", timeStyle: "short", timeZone: page.timeZone,
    });
    selectOptions(find("kind-filter"), page.kinds, "All types", kind => activityKinds[kind] || kind);
    selectOptions(find("year-filter"), page.years, "All years");
    renderActivities(page);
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
  await api("import", { method: "POST", body: formData(selected, merges) });
  selectFiles([]);
  find("files").value = "";
  feedback("Import complete.");
  await loadActivities();
});
find("cancel").onclick = () => { find("preview").hidden = true; };
for (const field of ["filter", "year-filter", "kind-filter"]) {
  find(field).onchange = () => {
    activityPage = 1;
    loadActivities().catch(error => feedback(error.message, true));
  };
}
for (const [id, delta] of [["previous-page", -1], ["next-page", 1]]) {
  const button = find(id);
  button.onclick = async () => {
    activityPage += delta;
    try {
      await loadActivities();
    } catch (error) {
      activityPage -= delta;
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
start().catch((error) => feedback(error.message, true));
