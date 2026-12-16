import {
  type ActivityPage,
  type ActivityRace,
  type ActivitySummary,
  type ImportPreview,
  type ListedActivity,
  type Route,
  isActivityDetail,
  isActivityPage,
  isArchiveBackfillStatus,
  isBlogDeployment,
  isImportID,
  isImportPreview,
  isImportStatus,
  isLoginOptions,
  isRegistrationOptions,
  isSessionStatus,
  readJSON,
  send,
} from "./api.js";

function element<T extends Element>(id: string, kind: new () => T): T {
  const result = document.getElementById(id);
  if (!(result instanceof kind))
    throw new Error("Missing or invalid control: " + id);
  return result;
}

const ui = {
  activities: element("activities", HTMLElement),
  activityList: element("activity-list", HTMLElement),
  archiveBackfill: element("archive-backfill", HTMLElement),
  archiveBackfillButton: element("archive-backfill-button", HTMLButtonElement),
  archiveBackfillStatus: element("archive-backfill-status", HTMLElement),
  addKey: element("add-key", HTMLButtonElement),
  auth: element("auth", HTMLElement),
  backToActivities: element("back-to-activities", HTMLAnchorElement),
  blogDeploy: element("blog-deploy", HTMLButtonElement),
  blogRun: element("blog-run", HTMLAnchorElement),
  bulkActions: element("bulk-actions", HTMLElement),
  cancel: element("cancel", HTMLButtonElement),
  commit: element("commit", HTMLButtonElement),
  deleteSelected: element("delete-selected", HTMLButtonElement),
  drop: element("drop", HTMLElement),
  empty: element("empty", HTMLElement),
  enroll: element("enroll", HTMLFormElement),
  enrollButton: element("enroll-button", HTMLButtonElement),
  fileLabel: element("file-label", HTMLElement),
  files: element("files", HTMLInputElement),
  filter: element("filter", HTMLSelectElement),
  incoming: element("incoming", HTMLElement),
  importSource: element("import-source", HTMLSelectElement),
  kindFilter: element("kind-filter", HTMLSelectElement),
  login: element("login", HTMLButtonElement),
  logout: element("logout", HTMLButtonElement),
  nextPage: element("next-page", HTMLButtonElement),
  notice: element("notice", HTMLElement),
  pageJump: element("page-jump", HTMLFormElement),
  pageNumber: element("page-number", HTMLInputElement),
  pageNumbers: element("page-numbers", HTMLElement),
  pageRange: element("page-range", HTMLElement),
  pagination: element("pagination", HTMLElement),
  preview: element("preview", HTMLElement),
  previewButton: element("preview-button", HTMLButtonElement),
  previousPage: element("previous-page", HTMLButtonElement),
  problems: element("problems", HTMLElement),
  raceClear: element("race-clear", HTMLButtonElement),
  raceEditor: element("race-editor", HTMLFormElement),
  raceFields: element("race-fields", HTMLFieldSetElement),
  raceName: element("race-name", HTMLInputElement),
  raceURL: element("race-url", HTMLInputElement),
  routeContent: element("route-content", HTMLElement),
  routeDetail: element("route-detail", HTMLElement),
  routeFigure: element("route-figure", HTMLElement),
  routeFinish: element("route-finish", SVGCircleElement),
  routeLine: element("route-line", SVGPathElement),
  routeStart: element("route-start", SVGCircleElement),
  routeSummary: element("route-summary", HTMLElement),
  routeTiles: element("route-tiles", SVGGElement),
  routeTitle: element("route-title", HTMLElement),
  selectPage: element("select-page", HTMLInputElement),
  selectionCount: element("selection-count", HTMLElement),
  session: element("session", HTMLElement),
  sourceFilter: element("source-filter", HTMLSelectElement),
  token: element("token", HTMLInputElement),
  upload: element("upload", HTMLFormElement),
  workspace: element("workspace", HTMLElement),
  yearFilter: element("year-filter", HTMLSelectElement),
};
let date = new Intl.DateTimeFormat(undefined, {
  dateStyle: "medium",
  timeStyle: "short",
});
const whole = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });
const kilometers = new Intl.NumberFormat(undefined, {
  minimumFractionDigits: 1,
  maximumFractionDigits: 1,
});
const routeID = /^\/admin\/activities\/([^/]+)$/.exec(location.pathname)?.[1];
let selected: File[] = [];
let activityPage = 1;
let pendingList: AbortController | undefined;
let pendingRoute: AbortController | undefined;
let deletingActivities = false;
const activityCheckboxes = new Map<string, HTMLInputElement>();
const selectedActivityIDs = new Set<string>();
const suggestions = new Map<string, HTMLSelectElement>();

function node<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  value?: string,
): HTMLElementTagNameMap[K] {
  const result = document.createElement(tag);
  if (value !== undefined) result.textContent = value;
  return result;
}

function feedback(message: string, error = false) {
  const notice = ui.notice;
  notice.hidden = message === "";
  notice.textContent = message;
  notice.classList.toggle("error", error);
}

function showError(error: unknown): void {
  feedback(
    error instanceof Error ? error.message : "The request failed.",
    true,
  );
}

function action(
  control: HTMLButtonElement | HTMLFieldSetElement,
  handler: () => Promise<void>,
) {
  return (event: Event) => {
    event.preventDefault();
    control.disabled = true;
    feedback("");
    void handler()
      .catch(showError)
      .finally(() => {
        control.disabled = false;
      });
  };
}

async function passkey(register: boolean, token?: string): Promise<void> {
  if (
    typeof window.PublicKeyCredential !== "function" ||
    typeof window.PublicKeyCredential.parseCreationOptionsFromJSON !==
      "function" ||
    typeof window.PublicKeyCredential.parseRequestOptionsFromJSON !== "function"
  ) {
    throw new Error("Open this page over HTTPS in an up-to-date browser.");
  }
  const operation = register ? "register" : "login";
  const beginPath = operation + "/begin";
  const options: RequestInit = {
    method: "POST",
    ...(token !== undefined && token !== ""
      ? { headers: { "X-Bootstrap-Token": token } }
      : {}),
  };
  const credential = register
    ? await navigator.credentials.create({
        publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(
          (await readJSON(beginPath, isRegistrationOptions, options)).publicKey,
        ),
      })
    : await navigator.credentials.get({
        publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(
          (await readJSON(beginPath, isLoginOptions, options)).publicKey,
        ),
      });
  if (!(credential instanceof PublicKeyCredential))
    throw new Error("No passkey was selected.");
  await send(operation + "/finish", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(credential),
  });
  ui.token.value = "";
  await start();
}

function summary(item: ActivitySummary) {
  return (
    date.format(new Date(item.date)) +
    " · " +
    kilometers.format(item.distanceKm) +
    " km"
  );
}

const activityKinds = new Map(
  Object.entries({
    run: "Running",
    hike: "Hiking",
    walk: "Walking",
    ride: "Outdoor cycling",
    indoor_walk: "Indoor walking",
    treadmill: "Treadmill",
    volleyball: "Volleyball",
    swim: "Swimming",
    strength: "Strength",
    workout: "Workout",
    yoga: "Yoga",
    elliptical: "Elliptical",
    stair: "Stair climbing",
  }),
);

const sourceLabels = new Map([
  ["health", "Apple Health JSON"],
  ["zepp", "Zepp Life TCX"],
  ["xiaomi", "Xiaomi Mi Fitness TCX"],
  ["tcx", "JoyRun TCX"],
]);

function selectOptions(
  select: HTMLSelectElement,
  values: (string | number)[],
  placeholder: string,
  label = (value: string) => value,
) {
  const current = select.value;
  const next = values.map(String);
  if (current && !next.includes(current)) next.push(current);
  select.replaceChildren(
    new Option(placeholder, ""),
    ...next.map((value) => new Option(label(value), value)),
  );
  select.value = current;
}

function activityQuery() {
  return new URLSearchParams({
    page: String(activityPage),
    status: ui.filter.value,
    kind: ui.kindFilter.value,
    year: ui.yearFilter.value,
    source: ui.sourceFilter.value,
  });
}

function saveFilters() {
  const url = new URL(location.href);
  for (const [key, value] of activityQuery()) {
    if (
      !value ||
      (key === "status" && value === "active") ||
      (key === "page" && value === "1")
    ) {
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
  if (status !== null && ["active", "hidden", "all"].includes(status))
    ui.filter.value = status;
  const source = query.get("source");
  if (source !== null && sourceLabels.has(source))
    ui.sourceFilter.value = source;
  const kind = query.get("kind");
  const kindLabel = kind !== null ? activityKinds.get(kind) : undefined;
  if (kind !== null && kindLabel !== undefined) {
    const select = ui.kindFilter;
    select.add(new Option(kindLabel, kind));
    select.value = kind;
  }
  const year = Number(query.get("year"));
  if (Number.isInteger(year) && year >= 1 && year <= 9999) {
    const select = ui.yearFilter;
    select.add(new Option(String(year), String(year)));
    select.value = String(year);
  }
  const page = Number(query.get("page"));
  if (Number.isInteger(page) && page >= 1 && page <= 2147483647)
    activityPage = page;
}

function updateSelection() {
  const count = selectedActivityIDs.size;
  const total = activityCheckboxes.size;
  ui.bulkActions.hidden = total === 0;
  ui.selectPage.checked = total > 0 && count === total;
  ui.selectPage.indeterminate = count > 0 && count < total;
  ui.selectPage.disabled = deletingActivities;
  ui.deleteSelected.disabled = count === 0 || deletingActivities;
  ui.selectionCount.textContent = count
    ? whole.format(count) + " selected"
    : "";
  for (const checkbox of activityCheckboxes.values())
    checkbox.disabled = deletingActivities;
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

async function deleteActivities(ids: string[]) {
  if (!ids.length || deletingActivities) return;
  const count = ids.length;
  const prompt =
    count === 1
      ? "Permanently delete this activity and its source links?"
      : "Permanently delete " +
        whole.format(count) +
        " selected activities and their source links?";
  if (!window.confirm(prompt)) return;
  deletingActivities = true;
  updateSelection();
  try {
    await send("activities/bulk-delete", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ids }),
    });
    await loadActivities();
    feedback(
      count === 1
        ? "Activity deleted."
        : whole.format(count) + " activities deleted.",
    );
  } finally {
    deletingActivities = false;
    updateSelection();
  }
}

ui.selectPage.onchange = () => {
  selectedActivityIDs.clear();
  for (const [id, checkbox] of activityCheckboxes) {
    checkbox.checked = ui.selectPage.checked;
    if (checkbox.checked) selectedActivityIDs.add(id);
  }
  updateSelection();
};
ui.deleteSelected.onclick = () => {
  deleteActivities([...selectedActivityIDs]).catch(showError);
};

const tcxKinds = {
  run: "Outdoor running",
  walk: "Outdoor walking",
  hike: "Hiking",
};

function activityTypeEditor(item: ListedActivity, path: string) {
  const editor = node("div");
  editor.className = "activity-type-editor";
  const label = node("label", "Activity type");
  const select = node("select");
  select.setAttribute("aria-label", "Activity type for " + item.title);
  if (!Object.hasOwn(tcxKinds, item.kind)) {
    const current = new Option(
      activityKinds.get(item.kind) ?? item.kind,
      item.kind,
    );
    current.disabled = true;
    select.append(current);
  }
  for (const [kind, text] of Object.entries(tcxKinds))
    select.add(new Option(text, kind));
  select.value = item.kind;
  label.append(select);
  const save = node("button", "Save type");
  save.disabled = true;
  select.onchange = () => {
    save.disabled = select.value === item.kind;
  };
  save.onclick = action(save, async () => {
    await send(path + "/kind", {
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

function renderPagination(page: ActivityPage) {
  ui.pagination.hidden = page.total === 0;
  if (!page.total) return;
  const first = (page.page - 1) * page.limit + 1;
  const last = first + page.items.length - 1;
  ui.pageRange.textContent =
    whole.format(first) +
    "–" +
    whole.format(last) +
    " of " +
    whole.format(page.total) +
    " activities";
  ui.previousPage.disabled = page.page <= 1;
  ui.nextPage.disabled = page.page >= page.pages;
  ui.pageNumber.max = String(page.pages);
  ui.pageNumber.value = String(page.page);
  const visiblePages = [
    ...new Set([1, page.page - 1, page.page, page.page + 1, page.pages]),
  ]
    .filter((number) => number >= 1 && number <= page.pages)
    .sort((a, b) => a - b);
  const numbers = ui.pageNumbers;
  numbers.replaceChildren();
  let previous = 0;
  for (const number of visiblePages) {
    if (previous !== 0 && number > previous + 1) {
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
    button.onclick = () => {
      void navigateActivityPage(number);
    };
    numbers.append(button);
    previous = number;
  }
}

function renderActivities(page: ActivityPage) {
  const visible = page.items;
  const filtered =
    ui.kindFilter.value || ui.yearFilter.value || ui.sourceFilter.value;
  ui.empty.hidden = visible.length > 0;
  const emptyStatus: Record<string, string> = {
    hidden: "No hidden activities.",
  };
  ui.empty.textContent = filtered
    ? "No activities match these filters."
    : (emptyStatus[ui.filter.value] ?? "No activities to show.");
  renderPagination(page);
  ui.activities.replaceChildren(
    ...visible.map((item) => {
      const row = node("article");
      row.className = "row activity-row";
      const sources = node("div");
      const uniqueFiles = new Map(
        item.sources.map((source): [string, string] => [
          source.file,
          source.type,
        ]),
      );
      for (const [id, type] of uniqueFiles) {
        if (sources.childElementCount) sources.append(node("small", " · "));
        const link = node("a", sourceLabels.get(type) ?? "Original file");
        link.href = "/admin/api/files/" + encodeURIComponent(id);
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
      const link = node("a", item.title);
      link.href =
        "/admin/activities/" + encodeURIComponent(item.id) + location.search;
      heading.append(link);
      title.append(heading);
      if (item.hidden && !item.deleted) title.append(node("small", "Hidden"));

      const actions = node("div");
      actions.className = "actions activity-actions";
      const path = "activities/" + encodeURIComponent(item.id);
      const state = node("button", item.hidden ? "Show" : "Hide");
      state.onclick = action(state, async () => {
        await send(path + (item.hidden ? "/show" : "/hide"), {
          method: "POST",
        });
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
    }),
  );
  updateSelection();
}

async function loadActivities() {
  clearSelection();
  pendingList?.abort();
  pendingList = new AbortController();
  const signal = pendingList.signal;
  try {
    const page = await readJSON(
      "activities?" + activityQuery().toString(),
      isActivityPage,
      { signal },
    );
    if (signal.aborted) return;
    activityPage = page.page;
    date = new Intl.DateTimeFormat(undefined, {
      dateStyle: "medium",
      timeStyle: "short",
      timeZone: page.timeZone,
    });
    selectOptions(
      ui.kindFilter,
      page.kinds,
      "All types",
      (kind) => activityKinds.get(kind) ?? kind,
    );
    selectOptions(ui.yearFilter, page.years, "All years");
    saveFilters();
    renderActivities(page);
  } catch (error) {
    if (!signal.aborted) throw error;
  }
}

function drawRoute(route: Route) {
  const width = 800;
  const height = 480;
  const margin = 30;
  const radians = Math.PI / 180;
  let west = Infinity,
    east = -Infinity,
    north = Infinity,
    south = -Infinity;
  let longitude = route[0][0];
  let previous = longitude;
  const points = route.map(([lng, lat]): [number, number] => {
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
  const maxScale = (256 * 2 ** 18) / (2 * Math.PI);
  const scale = Math.min(
    (width - 2 * margin) / (east - west),
    (height - 2 * margin) / (south - north),
    maxScale,
  );
  const centerX = (west + east) / 2;
  const centerY = (north + south) / 2;
  const screenX = (x: number) => width / 2 + (x - centerX) * scale;
  const screenY = (y: number) => height / 2 + (y - centerY) * scale;
  const screen = points.map(([x, y]): [string, string] => [
    screenX(x).toFixed(2),
    screenY(y).toFixed(2),
  ]);
  const displayScale = Math.min(1, ui.routeDetail.clientWidth / width);
  const zoom = Math.max(
    0,
    Math.floor(Math.log2((scale * displayScale * 2 * Math.PI) / 256)),
  );
  const tileCount = 2 ** zoom;
  const tileAngle = (2 * Math.PI) / tileCount;
  const tileSize = tileAngle * scale;
  const firstTile = (center: number, size: number) =>
    Math.floor((center - size / (2 * scale) + Math.PI) / tileAngle);
  const lastTile = (center: number, size: number) =>
    Math.ceil((center + size / (2 * scale) + Math.PI) / tileAngle);
  const tiles = document.createDocumentFragment();
  for (let x = firstTile(centerX, width); x < lastTile(centerX, width); x++) {
    const column = ((x % tileCount) + tileCount) % tileCount;
    for (
      let y = Math.max(0, firstTile(centerY, height));
      y < Math.min(tileCount, lastTile(centerY, height));
      y++
    ) {
      const tile = document.createElementNS(
        "http://www.w3.org/2000/svg",
        "image",
      );
      tile.setAttribute(
        "href",
        `https://tile.openstreetmap.org/${String(zoom)}/${String(column)}/${String(y)}.png`,
      );
      tile.setAttribute("x", String(screenX(x * tileAngle - Math.PI)));
      tile.setAttribute("y", String(screenY(y * tileAngle - Math.PI)));
      tile.setAttribute("width", String(tileSize));
      tile.setAttribute("height", String(tileSize));
      tiles.append(tile);
    }
  }
  ui.routeTiles.replaceChildren(tiles);
  ui.routeLine.setAttribute(
    "d",
    "M" + screen.map((point) => point.join(",")).join("L"),
  );
  const endpoints = [
    [ui.routeStart, screen[0]],
    [ui.routeFinish, screen.at(-1)],
  ] as const;
  for (const [marker, point] of endpoints) {
    if (point === undefined) continue;
    const [x, y] = point;
    marker.setAttribute("cx", x);
    marker.setAttribute("cy", y);
  }
}

function showRace(race: ActivityRace | undefined) {
  ui.raceName.value = race?.name ?? "";
  ui.raceURL.value = race?.url ?? "";
  ui.raceClear.hidden = race === undefined;
}

async function saveRace(id: string, race: ActivityRace) {
  await send("activities/" + id + "/race", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(race),
  });
  showRace(race.name ? race : undefined);
  feedback(race.name ? "Race details saved." : "Race removed.");
}

async function loadActivityDetail(id: string, signal: AbortSignal) {
  let result;
  try {
    result = await readJSON("activities/" + id, isActivityDetail, { signal });
  } catch (error) {
    if (signal.aborted) return;
    throw error;
  }
  if (signal.aborted) return;
  const { activity, timeZone, deleted } = result;
  date = new Intl.DateTimeFormat(undefined, {
    dateStyle: "medium",
    timeStyle: "short",
    timeZone,
  });
  const metrics = [
    summary(activity),
    whole.format(activity.durationMinutes) + " min",
  ];
  if (activity.ascentMeters !== undefined)
    metrics.push(whole.format(activity.ascentMeters) + " m ascent");
  ui.routeTitle.textContent = activity.title;
  ui.routeSummary.textContent = metrics.join(" · ");
  if (activity.route) drawRoute(activity.route);
  ui.routeFigure.hidden = activity.route === undefined;
  ui.raceEditor.hidden = deleted === true;
  showRace(activity.race);
  ui.raceEditor.onsubmit = action(ui.raceFields, () =>
    saveRace(id, {
      name: ui.raceName.value.trim(),
      url: ui.raceURL.value.trim(),
    }),
  );
  ui.raceClear.onclick = action(ui.raceFields, () =>
    saveRace(id, { name: "" }),
  );
  ui.routeContent.hidden = false;
}

function renderPreview(preview: ImportPreview) {
  suggestions.clear();
  ui.problems.replaceChildren(
    ...preview.problems.map((problem) =>
      node("li", problem.name + " — " + problem.message),
    ),
  );
  ui.incoming.replaceChildren(
    ...preview.activities.map((item) => {
      const row = node("div");
      row.className = "row";
      row.append(
        node("strong", item.name),
        node("small", summary(item.activity)),
      );
      if (item.metadataUpdate === true) {
        row.append(node("small", "Ready to update activity details"));
      } else if (item.duplicate) {
        row.append(node("small", "Already included"));
      } else if (item.sameStart) {
        row.append(
          node(
            "small",
            "Same start time. File will be attached to " +
              summary(item.sameStart) +
              ".",
          ),
        );
      } else if (item.matches !== null && item.matches.length > 0) {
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
    }),
  );
  ui.commit.hidden = !preview.activities.some(
    (item) => !item.duplicate || item.metadataUpdate === true,
  );
  ui.preview.hidden = false;
  ui.preview.scrollIntoView({ block: "nearest" });
}

function formData(files: File[], merges?: Record<string, string>) {
  const data = new FormData();
  for (const file of files) data.append("files", file);
  if (merges !== undefined) data.append("merges", JSON.stringify(merges));
  return data;
}

function selectFiles(files: Iterable<File>) {
  selected = Array.from(files);
  ui.preview.hidden = true;
  ui.fileLabel.textContent =
    selected.length > 0
      ? whole.format(selected.length) +
        (selected.length === 1 ? " file selected " : " files selected ")
      : "Drop files or choose files";
}

ui.files.onchange = () => {
  selectFiles(ui.files.files ?? []);
};
ui.drop.ondragover = (event) => {
  event.preventDefault();
};
ui.drop.ondrop = (event) => {
  event.preventDefault();
  selectFiles(event.dataTransfer?.files ?? []);
};
function importPath(source: string) {
  return source ? "import/" + encodeURIComponent(source) : "import";
}

ui.importSource.onchange = () => {
  ui.preview.hidden = true;
};
ui.upload.onsubmit = action(ui.previewButton, async () => {
  if (!selected.length) throw new Error("Choose TCX or ZIP files first.");
  const files = selected;
  const source = ui.importSource.value;
  const preview = await readJSON(
    importPath(source) + "/preview",
    isImportPreview,
    {
      method: "POST",
      body: formData(files),
    },
  );
  if (files === selected && source === ui.importSource.value)
    renderPreview(preview);
});
ui.commit.onclick = action(ui.commit, async () => {
  const merges = Object.fromEntries(
    Array.from(suggestions)
      .filter(([, select]) => select.value)
      .map(([key, select]) => [key, select.value]),
  );
  const job = await readJSON(importPath(ui.importSource.value), isImportID, {
    method: "POST",
    body: formData(selected, merges),
  });
  selectFiles([]);
  ui.files.value = "";
  feedback("Import queued.");
  for (;;) {
    await new Promise((resolve) => setTimeout(resolve, 1000));
    const status = await readJSON(
      "import/" + encodeURIComponent(job.id),
      isImportStatus,
    );
    if (status.state === "pending") continue;
    if (status.state === "failed") {
      throw new Error(
        status.message === ""
          ? "Import failed."
          : (status.message ?? "Import failed."),
      );
    }
    feedback("Import complete.");
    await loadActivities();
    break;
  }
});
ui.cancel.onclick = () => {
  ui.preview.hidden = true;
};
for (const filter of [
  ui.filter,
  ui.yearFilter,
  ui.kindFilter,
  ui.sourceFilter,
]) {
  filter.onchange = () => {
    activityPage = 1;
    saveFilters();
    loadActivities().catch(showError);
  };
}
ui.previousPage.onclick = () => {
  void navigateActivityPage(activityPage - 1);
};
ui.nextPage.onclick = () => {
  void navigateActivityPage(activityPage + 1);
};
ui.pageJump.onsubmit = (event) => {
  event.preventDefault();
  void navigateActivityPage(ui.pageNumber.valueAsNumber);
};

async function navigateActivityPage(page: number) {
  if (
    !Number.isInteger(page) ||
    page < 1 ||
    page > Number(ui.pageNumber.max) ||
    page === activityPage
  )
    return;
  const previous = activityPage;
  activityPage = page;
  saveFilters();
  try {
    await loadActivities();
  } catch (error) {
    activityPage = previous;
    ui.pageNumber.value = String(previous);
    saveFilters();
    showError(error);
  }
}
ui.enroll.onsubmit = action(ui.enrollButton, () =>
  passkey(true, ui.token.value),
);
ui.login.onclick = action(ui.login, () => passkey(false));
ui.addKey.onclick = action(ui.addKey, () => passkey(true));
ui.logout.onclick = action(ui.logout, async () => {
  await send("logout", { method: "POST" });
  await start();
});

function watchBlogDeployment(enabled: boolean, signal: AbortSignal): void {
  ui.blogDeploy.hidden = !enabled;
  ui.blogRun.hidden = true;
  ui.blogRun.removeAttribute("href");
  if (!enabled) return;

  let timer: number | undefined;
  let revision = 0;
  signal.addEventListener(
    "abort",
    () => {
      window.clearTimeout(timer);
    },
    { once: true },
  );

  async function refresh(deploy = false): Promise<void> {
    const request = ++revision;
    window.clearTimeout(timer);
    try {
      const { runURL } = await readJSON("blog-deploy", isBlogDeployment, {
        method: deploy ? "POST" : "GET",
        signal,
      });
      if (signal.aborted || request !== revision) return;
      ui.blogDeploy.hidden = runURL !== null;
      ui.blogRun.hidden = runURL === null;
      if (runURL === null) ui.blogRun.removeAttribute("href");
      else ui.blogRun.href = runURL;
    } catch (error) {
      if (deploy && !signal.aborted) throw error;
    } finally {
      if (!signal.aborted && request === revision)
        timer = window.setTimeout(() => void refresh(), 10_000);
    }
  }

  ui.blogDeploy.onclick = action(ui.blogDeploy, () => refresh(true));
  void refresh();
}

function watchArchiveBackfill(enabled: boolean, signal: AbortSignal) {
  const {
    archiveBackfill,
    archiveBackfillButton: button,
    archiveBackfillStatus: notice,
  } = ui;
  archiveBackfill.hidden = !enabled;
  if (!enabled) return;
  const path = "import/backfill";
  let timer: number | undefined;
  signal.addEventListener(
    "abort",
    () => {
      window.clearTimeout(timer);
    },
    {
      once: true,
    },
  );

  async function refresh(enqueue = false) {
    button.disabled = true;
    try {
      const job = enqueue
        ? await readJSON(path, isImportID, { method: "POST", signal })
        : null;
      const status = job
        ? await readJSON(
            "import/" + encodeURIComponent(job.id),
            isImportStatus,
            { signal },
          )
        : await readJSON(path, isArchiveBackfillStatus, { signal });
      if (signal.aborted) return;
      if (status?.state === "pending") {
        notice.textContent = "Checking archived TCX files…";
        timer = window.setTimeout(() => void refresh(), 1000);
        return;
      }
      notice.textContent =
        status?.state === "complete"
          ? ("Backfill complete. " + (status.message ?? "")).trim()
          : (status?.message ??
            "Calculate missing running best efforts and hiking ascent from archived originals.");
    } catch (error) {
      if (signal.aborted) return;
      showError(error);
    }
    button.disabled = false;
  }

  button.onclick = () => void refresh(true);
  void refresh();
}

async function start() {
  pendingRoute?.abort();
  pendingRoute = new AbortController();
  const signal = pendingRoute.signal;
  const status = await readJSON("status", isSessionStatus, { signal });
  if (signal.aborted) return;
  ui.session.hidden = !status.signedIn;
  watchBlogDeployment(status.blogDeployment, signal);
  watchArchiveBackfill(
    status.signedIn && status.archiveBackfill && routeID === undefined,
    signal,
  );
  ui.logout.hidden = !status.enrolled;
  ui.workspace.hidden = !status.signedIn;
  ui.auth.hidden = status.signedIn;
  ui.enroll.hidden = !status.canBootstrap || status.enrolled;
  ui.login.hidden = !status.enrolled;
  ui.activityList.hidden = routeID !== undefined;
  ui.routeDetail.hidden = routeID === undefined || !status.signedIn;
  ui.routeContent.hidden = true;
  if (!status.signedIn) {
    ui.routeTiles.replaceChildren();
    ui.routeLine.removeAttribute("d");
  }
  if (status.signedIn) {
    if (routeID !== undefined) await loadActivityDetail(routeID, signal);
    else await loadActivities();
  } else if (!status.enrolled && !status.canBootstrap)
    feedback(
      "Set an administrator setup token to enroll the first passkey.",
      true,
    );
}
if (routeID !== undefined)
  ui.backToActivities.href = "/admin/" + location.search;
else restoreFilters();
start().catch(showError);
