// Frontend of the local VM NS3 Lab window. It talks only to the Go adapter
// bound by Wails; no CLI output is parsed and no database is opened directly.

declare global {
  interface Window {
    go: any;
    runtime: any;
  }
}

const api = window.go.gui.Adapter;

type Plan = {
  schema_version: number;
  channel_delay_one_way_ms: number[];
  channel_rate_mbps: number[];
  loss_per_direction_pct: number[];
  repeats: number;
  random_seed: number;
  run_timeout_s: number;
  parallelism: number;
  quality_profile: string;
};

type PlanView = { Name: string; Path: string; Plan: Plan; Error: string };
type ProjectInfo = { Name: string; Machines: any[]; Ports: Record<string, number>; Series: number };
type SeriesInfo = { ID: string; Plan: Plan; Runs: number; Valid: number; CreatedAt: string };
type SnapshotInfo = { ID: string; Series: string; Seq: number; Digest: string; Version: number; Path: string; Plan: Plan };

const state = {
  defaults: null as any,
  projects: [] as ProjectInfo[],
  plans: [] as PlanView[],
  series: [] as SeriesInfo[],
  snapshots: [] as SnapshotInfo[],
  project: "",
  seriesId: "",
  detail: null as any,
  busy: false,
  active: null as { project: string; series: string; attempt: string } | null,
};

function $<T extends HTMLElement = HTMLElement>(id: string): T {
  return document.getElementById(id) as T;
}

function esc(value: unknown): string {
  return String(value ?? "").replace(/[&<>"']/g, (ch) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[ch] as string));
}

function errText(error: unknown): string {
  if (!error) return "неизвестная ошибка";
  if (typeof error === "string") return error;
  if (error instanceof Error) return error.message;
  try { return JSON.stringify(error); } catch { return String(error); }
}

function setPill(text: string, kind: "idle" | "ready" | "running" | "stop" | "error" | "success") {
  const pill = $("state-pill");
  pill.textContent = text;
  pill.className = `pill ${kind}`;
}

function setBusy(busy: boolean, label = "") {
  state.busy = busy;
  document.querySelectorAll<HTMLButtonElement>("button.op").forEach((button) => { button.disabled = busy; });
  $<HTMLSelectElement>("project-select").disabled = busy;
  $<HTMLButtonElement>("refresh").disabled = busy;
  $<HTMLButtonElement>("cancel").hidden = !busy;
  if (!busy) {
    state.active = null;
    renderActiveSeries();
  }
  $("operation-text").textContent = busy ? `Выполняется: ${label}` : "";
  if (busy) setPill("Выполняется", "running");
}

function renderActiveSeries() {
  const active = state.active;
  $("active-series").textContent = active ? `Серия ${active.series}${active.attempt ? ` · попытка ${active.attempt}` : ""}` : "";
  $("active-status").hidden = !active;
  $("active-stop").hidden = !active;
}

function logEvent(text: string) {
  const log = $("event-log");
  const stamp = new Date().toLocaleTimeString("ru-RU");
  log.textContent += `[${stamp}] ${text}\n`;
  log.scrollTop = log.scrollHeight;
}

function showSummary(id: string, html: string, error = false) {
  const node = $(id);
  node.innerHTML = `<div class="${error ? "error" : "ok"}">${html}</div>`;
  if (error) setPill("Ошибка", "error");
}

async function withOperation<T>(label: string, call: () => Promise<T>): Promise<T | undefined> {
  if (state.busy) { logEvent("Операция уже выполняется; повторный запуск отклонён."); return undefined; }
  setBusy(true, label);
  $("operation-error").hidden = true;
  logEvent(`▶ ${label}`);
  try {
    const result = await call();
    logEvent(`✔ ${label}: успех`);
    setPill("Успех", "success");
    return result;
  } catch (error) {
    logEvent(`✖ ${label}: ${errText(error)}`);
    setPill("Ошибка", "error");
    $("operation-error").textContent = errText(error);
    $("operation-error").hidden = false;
    return undefined;
  } finally {
    setBusy(false);
    void loadSeries();
    void loadSnapshots();
  }
}

async function call<T>(fn: () => Promise<T>): Promise<T> {
  return await fn();
}

function formPlan(): any {
  return {
    delay_ms: Number($<HTMLSelectElement>("plan-delay").value),
    rate_mbps: Number($<HTMLSelectElement>("plan-rate").value),
    loss_pct: Number($<HTMLSelectElement>("plan-loss").value),
    repeats: Number($<HTMLSelectElement>("plan-repeats").value),
    random_seed: Number($<HTMLInputElement>("plan-seed").value),
    run_timeout_s: Number($<HTMLInputElement>("plan-timeout").value),
    parallelism: 1,
    quality_profile: "validated-local-v1",
  };
}

async function init() {
  try {
    state.defaults = await api.Defaults();
    $("root-path").textContent = state.defaults.Root;
    $<HTMLInputElement>("config-path").value = state.defaults.Config;
    $<HTMLInputElement>("build-script").value = state.defaults.BuildScript;
    $<HTMLInputElement>("scenario-file").value = state.defaults.Scenario;
    $<HTMLInputElement>("demo-rtt").value = "";
    state.plans = (await api.Plans()) ?? [];
    fillPlanSelect("demo-control", state.defaults.ControlPlan);
    fillPlanSelect("demo-a", state.defaults.SeriesAPlan);
    fillPlanSelect("demo-b", state.defaults.SeriesBPlan);
    await loadProjects();
  } catch (error) {
    setPill("Ошибка запуска", "error");
    showSummary("prepare-summary", esc(errText(error)), true);
  }
}

function fillPlanSelect(id: string, preferred: string) {
  const select = $<HTMLSelectElement>(id);
  select.innerHTML = "";
  for (const plan of state.plans) {
    const option = document.createElement("option");
    option.value = plan.Path;
    const delay = plan.Plan?.channel_delay_one_way_ms?.[0];
    const repeats = plan.Plan?.repeats;
    option.textContent = plan.Error ? `${plan.Name} (ошибка)` : `${plan.Name} — ${delay} мс, ${repeats} повт.`;
    if (plan.Error) option.disabled = true;
    select.appendChild(option);
  }
  if (preferred) select.value = preferred;
}

async function loadProjects(preferred = state.project) {
  state.projects = (await api.Projects()) ?? [];
  const select = $<HTMLSelectElement>("project-select");
  select.innerHTML = "";
  if (state.projects.length === 0) {
    const option = document.createElement("option");
    option.textContent = "Нет подготовленных проектов";
    option.value = "";
    select.appendChild(option);
    state.project = "";
    renderRoles();
    return;
  }
  for (const project of state.projects) {
    const option = document.createElement("option");
    option.value = project.Name;
    option.textContent = `${project.Name} (${project.Series} серий)`;
    select.appendChild(option);
  }
  const project = state.projects.some((item) => item.Name === preferred) ? preferred : state.projects[0].Name;
  if (state.project !== project) resetHistory();
  state.project = project;
  select.value = state.project;
  renderRoles();
  await loadSeries();
  await loadSnapshots();
}

function resetHistory() {
  state.seriesId = "";
  state.detail = null;
  $("series-id").textContent = "Серия не выбрана";
  $("series-summary").textContent = "";
  $("compare-result").textContent = "";
  renderDetail();
}

function renderRoles(guests?: any[]) {
  const body = $("roles-table").querySelector("tbody")!;
  body.innerHTML = "";
  const project = state.projects.find((item) => item.Name === state.project);
  if (!project) {
    body.innerHTML = `<tr><td colspan="4" class="muted">Проект не выбран.</td></tr>`;
    return;
  }
  for (const machine of project.Machines) {
    const status = guests?.find((guest: any) => guest.role === machine.role);
    const row = document.createElement("tr");
    row.innerHTML = `<td>${esc(machine.role)}</td><td>${esc(machine.uuid)}</td>
      <td>${esc(project.Ports[machine.role] ?? "—")}</td>
      <td>${status ? `<span class="status-ok">SSH готов</span>` : `<span class="muted">не проверялся</span>`}</td>`;
    body.appendChild(row);
  }
}

async function loadSeries() {
  if (!state.project) { state.series = []; renderSeries(); return; }
  try {
    const project = state.project;
    const series = await api.Series(project);
    if (state.project !== project) return;
    state.series = series ?? [];
  } catch (error) {
    state.series = [];
    logEvent(`История: ${errText(error)}`);
  }
  renderSeries();
}

function renderSeries() {
  const body = $("series-table").querySelector("tbody")!;
  body.innerHTML = "";
  if (state.series.length === 0) {
    body.innerHTML = `<tr><td colspan="5" class="muted">Серий пока нет.</td></tr>`;
    return;
  }
  for (const series of state.series) {
    const row = document.createElement("tr");
    row.innerHTML = `<td><button class="link"><code>${esc(series.ID)}</code></button></td>
      <td>${esc(series.Plan.channel_delay_one_way_ms?.[0] ?? "—")}</td>
      <td>${esc(series.Plan.repeats)}</td>
      <td>${esc(series.Valid)} / ${esc(series.Runs)}</td>
      <td>${esc(series.CreatedAt || "—")}</td>`;
    row.onclick = () => { void selectSeries(series.ID); };
    if (series.ID === state.seriesId) row.classList.add("selected");
    body.appendChild(row);
  }
}

async function selectSeries(seriesId: string) {
  if (seriesId !== state.seriesId) $("attempt-files").textContent = "Выберите попытку или снимок.";
  state.seriesId = seriesId;
  renderSeries();
  $("series-id").textContent = `Серия ${seriesId}`;
  await refreshDetail();
}

async function refreshDetail() {
  if (!state.project || !state.seriesId) { state.detail = null; renderDetail(); return; }
  const { project, seriesId } = state;
  try {
    const detail = await api.SeriesDetail(project, seriesId);
    if (state.project !== project || state.seriesId !== seriesId) return;
    state.detail = detail;
  } catch (error) {
    if (state.project !== project || state.seriesId !== seriesId) return;
    state.detail = null;
    renderDetail();
    showSummary("series-summary", esc(errText(error)), true);
    return;
  }
  renderDetail();
}

function renderDetail() {
  const attemptsBody = $("attempts-table").querySelector("tbody")!;
  const reportsBody = $("reports-table").querySelector("tbody")!;
  attemptsBody.innerHTML = "";
  reportsBody.innerHTML = "";
  if (!state.detail) {
    $("effective-table").querySelector("tbody")!.textContent = "";
    attemptsBody.innerHTML = `<tr><td colspan="6" class="muted">Серия не выбрана.</td></tr>`;
    reportsBody.innerHTML = `<tr><td colspan="3" class="muted">Снимков нет.</td></tr>`;
    $("attempt-files").textContent = "Выберите попытку.";
    return;
  }
  const detail = state.detail;
  const attempts = detail.Attempts ?? [];
  const reports = detail.Reports ?? [];
  if (attempts.length === 0) {
    attemptsBody.innerHTML = `<tr><td colspan="6" class="muted">Попыток нет.</td></tr>`;
  }
  for (const attempt of attempts) {
    const row = document.createElement("tr");
    row.innerHTML = `<td>${esc(attempt.Repeat)}</td><td><code>${esc(attempt.ID)}</code></td>
      <td><span class="badge ${esc(attempt.Status)}">${esc(attempt.Status)}</span></td>
      <td>${esc(attempt.StartedAt)}</td><td>${esc(attempt.Reason)}</td>
      <td><button class="link" data-attempt="${esc(attempt.ID)}">Показать файлы</button></td>`;
    row.querySelector("button")!.addEventListener("click", () => { void showAttemptFiles(attempt.ID); });
    attemptsBody.appendChild(row);
  }
  for (const report of reports) {
    const row = document.createElement("tr");
    row.innerHTML = `<td><code>${esc(report.ID)}</code></td><td>${esc(report.Version)}</td>
      <td><button class="link" data-report="${esc(report.ID)}">Открыть материалы</button></td>`;
    row.querySelector("button")!.addEventListener("click", () => { void showReportFiles(report.ID); });
    reportsBody.appendChild(row);
  }
  if (reports.length === 0) {
    reportsBody.innerHTML = `<tr><td colspan="3" class="muted">Снимков отчётов нет.</td></tr>`;
  }
  const runs = detail.Snapshot?.Runs || [];
  const valid = runs.filter((run: any) => run.Attempt).length;
  const planned = detail.Plan.repeats;
  showSummary("series-summary", `Принято ${valid} из ${planned} повторов. Снимков: ${reports.length}.`, false);
  renderEffective(runs, detail.Plan);
}

async function showAttemptFiles(attemptId: string) {
  try {
    const files = await api.AttemptFiles(state.project, attemptId);
    const available = files.filter((file: any) => file.Available);
    const missing = files.filter((file: any) => !file.Available);
    const node = $("attempt-files");
    node.innerHTML = `<div>Попытка <code>${esc(attemptId)}</code></div>`;
    const list = document.createElement("div");
    for (const file of available) {
      const button = document.createElement("button");
      button.className = "link";
      button.textContent = file.Name;
      button.onclick = () => void openPath(file.Path);
      list.appendChild(button);
      list.appendChild(document.createTextNode("  "));
    }
    node.appendChild(list);
    if (missing.length) {
      const tail = document.createElement("div");
      tail.className = "muted";
      tail.textContent = `Отсутствуют: ${missing.map((file: any) => file.Name).join(", ")}`;
      node.appendChild(tail);
    }
  } catch (error) {
    showSummary("attempt-files", esc(errText(error)), true);
  }
}

async function showReportFiles(reportId: string) {
  try {
    const files = await api.ReportFiles(state.project, reportId);
    const node = $("attempt-files");
    node.innerHTML = `<div>Снимок <code>${esc(reportId)}</code></div>`;
    for (const file of files) {
      if (!file.Available) {
        const span = document.createElement("div");
        span.className = "muted";
        span.textContent = `${file.Name}: отсутствует`;
        node.appendChild(span);
        continue;
      }
      const button = document.createElement("button");
      button.className = "link";
      button.textContent = file.Name;
      button.onclick = () => void openPath(file.Path);
      node.appendChild(button);
      node.appendChild(document.createTextNode("  "));
    }
  } catch (error) {
    showSummary("attempt-files", esc(errText(error)), true);
  }
}

function renderEffective(runs: any[], plan: Plan) {
  const body = $("effective-table").querySelector("tbody")!;
  body.innerHTML = "";
  const accepted = runs.filter((run: any) => run.Attempt);
  const planned = {
    delay_ms: plan.channel_delay_one_way_ms?.[0] ?? 0,
    rate_mbps: plan.channel_rate_mbps?.[0] ?? 10,
    loss_pct: plan.loss_per_direction_pct?.[0] ?? 0,
    seed: plan.random_seed,
  };
  const expected: [string, string, (run: any) => string][] = [
    ["Задержка, мс", String(planned.delay_ms), (run) => String(run.Conditions?.delay_ms ?? "")],
    ["Скорость, Мбит/с", String(planned.rate_mbps), (run) => {
      const bps = Number(run.Conditions?.rate_bps ?? 0);
      return bps ? String(bps / 1_000_000) : "";
    }],
    ["Потери, %", String(planned.loss_pct), (run) => String(run.Conditions?.loss_percent ?? "")],
    ["random_seed", String(planned.seed), (run) => String(run.Conditions?.seed ?? "")],
  ];
  for (const [label, planned, read] of expected) {
    const actual = accepted.map(read).filter((value: string) => value !== "");
    const unique = Array.from(new Set(actual));
    const cell = unique.length === 0 ? "нет данных" : unique.join(" | ");
    const matched = actual.length === accepted.length && unique.length === 1 && unique[0] === planned;
    const row = document.createElement("tr");
    row.innerHTML = `<td>${esc(label)}</td><td>${esc(planned)}</td><td>${esc(cell)}</td>
      <td>${unique.some((value) => value !== planned) ? `<span class="status-bad">расходится</span>` : matched ? `<span class="status-ok">совпадает</span>` : `<span class="muted">не подтверждено</span>`}</td>`;
    body.appendChild(row);
  }
  const repeats = document.createElement("tr");
  repeats.innerHTML = `<td>Повторы</td><td>${esc(plan.repeats)}</td><td colspan="2">${accepted.length} зачтено по результатам серии</td>`;
  body.appendChild(repeats);
}

async function loadSnapshots() {
  if (!state.project) { state.snapshots = []; fillSnapshotSelects(); return; }
  try {
    const project = state.project;
    const snapshots = await api.Snapshots(project);
    if (state.project !== project) return;
    state.snapshots = snapshots ?? [];
  } catch (error) {
    state.snapshots = [];
    logEvent(`Снимки: ${errText(error)}`);
  }
  fillSnapshotSelects();
}

function snapshotLabel(snapshot: SnapshotInfo): string {
  const delay = snapshot.Plan?.channel_delay_one_way_ms?.[0] ?? "?";
  const repeats = snapshot.Plan?.repeats ?? "?";
  return `серия ${snapshot.Series.slice(0, 8)} · ${delay} мс · ${repeats} повт. · ${snapshot.ID.slice(0, 8)}`;
}

function fillSnapshotSelects() {
  for (const [id, fallback] of [["compare-base", 1], ["compare-candidate", 0]] as const) {
    const select = $<HTMLSelectElement>(id);
    const selected = select.value;
    select.innerHTML = "";
    for (const snapshot of state.snapshots) {
      const option = document.createElement("option");
      option.value = snapshot.ID;
      option.textContent = snapshotLabel(snapshot);
      select.appendChild(option);
    }
    if (state.snapshots.some((snapshot) => snapshot.ID === selected)) select.value = selected;
    else select.selectedIndex = state.snapshots.length ? Math.min(fallback, state.snapshots.length - 1) : -1;
  }
}

async function openPath(path: string) {
  try {
    await api.OpenPath(state.project, path);
  } catch (error) {
    logEvent(`Не удалось открыть ${path}: ${errText(error)}`);
  }
}

async function runEnvironment() {
  const status = await withOperation("Проверка окружения", () => call(() => api.Environment(
    $<HTMLInputElement>("config-path").value,
    $<HTMLInputElement>("build-script").value,
    $<HTMLInputElement>("scenario-file").value)));
  if (!status) return;
  renderRoles();
  showSummary("prepare-summary",
    `Проект: ${esc(status.Project)}\nVBoxManage: ${esc(status.VBoxManage)}\nTShark: ${esc(status.TShark)}\nПорты: ${Object.entries(status.Ports || {}).map(([role, port]) => `${role}=${port}`).join(", ")}\nПредупреждения: ${esc((status.Warnings || []).join("; ") || "нет")}`);
  setPill("Окружение проверено", "ready");
}

async function runPrepare() {
  const result = await withOperation("Подготовка стенда", () => call(() => api.Prepare(
    $<HTMLInputElement>("config-path").value,
    $<HTMLInputElement>("build-script").value,
    $<HTMLInputElement>("scenario-file").value)));
  if (!result) return;
  await loadProjects(result.Project);
  renderRoles(result.Guests);
  showSummary("prepare-summary",
    `Проект: ${esc(result.Project)}\nSSH: ${result.Guests.map((guest: any) => `${guest.role}:${guest.ssh_port}`).join(", ")}\nМодель: ${esc(result.Model.Version)} ${esc(result.Model.BuildType)} ${result.Model.Reused ? "(переиспользована)" : "(собрана)"}\nCA: ${esc(result.CA.ClientSHA256)} (совпадает: ${result.CA.Match})\nPayload: ${result.Payload.Size} байт, SHA-256 ${esc(result.Payload.SHA256)}\nЖурнал: ${esc(result.LogPath)}`);
  setPill("Стенд подготовлен", "ready");
}

async function runInspect() {
  if (!state.project) return;
  const guests = await withOperation("Проверка SSH", () => call(() => api.Inspect(state.project)));
  if (!guests) return;
  renderRoles(guests);
  showSummary("prepare-summary", esc(guests.map((guest: any) => `${guest.role}: ${guest.hostname} · SSH ${guest.ssh} · порт ${guest.ssh_port}`).join("\n")));
  setPill("SSH готов", "ready");
}

async function runDown() {
  if (!state.project) return;
  const ok = await withOperation("Выключение стенда", async () => { await api.Down(state.project); return true; });
  if (!ok) return;
  renderRoles();
  showSummary("prepare-summary", "Клоны штатно выключены. Результаты сохранены.");
  setPill("Стенд выключен", "ready");
}

async function runDemo() {
  if (!state.project) { showSummary("prepare-summary", "Проект не выбран.", true); return; }
  const result = await withOperation("Демонстрация", () => call(() => api.Demo(
    state.project,
    $<HTMLSelectElement>("demo-control").value,
    $<HTMLSelectElement>("demo-a").value,
    $<HTMLSelectElement>("demo-b").value,
    $<HTMLInputElement>("demo-rtt").value)));
  if (!result) return;
  const line = (label: string, series: any) =>
    `${label}: серия ${series.Series}, снимок ${series.Snapshot}, ${series.Valid}/${series.Planned}, время ${series.MedianTime.toFixed(6)} с, скорость ${series.MedianGoodput.toFixed(6)} Мбит/с`;
  showSummary("demo-summary",
    `${line("Контроль", result.Control)}\n${line("A", result.A)}\n${line("B", result.B)}\nУсловия: ${esc(result.Conditions)}\nСравнение: ${esc(result.Comparison.Path)}\nОтчёты: ${esc(result.Control.Path)}; ${esc(result.A.Path)}; ${esc(result.B.Path)}`);
  setPill("Демонстрация завершена", "success");
  await loadProjects();
}

async function validatePlan() {
  const message = await api.ValidatePlan(formPlan());
  const node = $("plan-check");
  node.innerHTML = message ? `<div class="error">${esc(message)}</div>` : `<div class="ok">План допустим для validated-local-v1.</div>`;
  if (message) setPill("План отклонён", "error");
}

async function runCustom() {
  if (!state.project) return;
  const message = await api.ValidatePlan(formPlan());
  if (message) { showSummary("plan-check", esc(message), true); return; }
  const result = await withOperation("Пользовательский эксперимент", () => call(() => api.Run(state.project, formPlan())));
  if (!result) return;
  state.seriesId = result.Series;
  showSummary("plan-check", `Серия ${esc(result.Series)} завершена.`);
  await loadSeries();
  await selectSeries(result.Series);
  setPill("Серия выполнена", "success");
}

async function seriesStatus() {
  if (!state.project || !state.seriesId) return;
  try {
    const snapshot = await api.Status(state.project, state.seriesId);
    const valid = (snapshot.Runs || []).filter((run: any) => run.Attempt).length;
    showSummary("series-summary", `Статус прочитан: принято ${valid} из ${snapshot.Plan?.repeats ?? "?"}.`);
    await refreshDetail();
    const attempts = state.detail?.Attempts || [];
    const latest = attempts[attempts.length - 1];
    if (latest?.Status === "cancelled") {
      setPill("Остановка подтверждена", "success");
    } else if (latest?.Status === "interrupted") {
      setPill("Сбор прерван", "error");
    }
  } catch (error) {
    showSummary("series-summary", esc(errText(error)), true);
  }
}

async function seriesStop(project = state.project, series = state.seriesId) {
  if (!project || !series) return;
  try {
    await api.Stop(project, series);
    setPill("Запрошена остановка", "stop");
    $("operation-text").textContent = "Запрос остановки отправлен. Проверьте статус серии.";
  } catch (error) {
    showSummary("series-summary", esc(errText(error)), true);
    $("operation-error").textContent = errText(error);
    $("operation-error").hidden = false;
  }
}

async function seriesResume() {
  if (!state.project || !state.seriesId) return;
  const result = await withOperation("Возобновление серии", () => call(() => api.Resume(state.project, state.seriesId)));
  if (!result) return;
  showSummary("series-summary", `Серия ${esc(result.Series)} возобновлена; ID Run и номер повтора сохранены.`);
  await refreshDetail();
}

async function seriesReport() {
  if (!state.project || !state.seriesId) return;
  const result = await withOperation("Формирование отчёта", () => call(() => api.Report(
    state.project, state.seriesId, $<HTMLInputElement>("history-rtt").value)));
  if (!result) return;
  showSummary("series-summary", `Снимок ${esc(result.Snapshot)} сформирован.\n${esc(result.Path)}`);
  await loadSnapshots();
  await refreshDetail();
}

async function compareSnapshots() {
  const base = $<HTMLSelectElement>("compare-base").value;
  const candidate = $<HTMLSelectElement>("compare-candidate").value;
  if (!base || !candidate) {
    $("compare-result").innerHTML = `<div class="card muted">Нужны два сохранённых снимка.</div>`;
    return;
  }
  if (base === candidate) {
    $("compare-result").innerHTML = `<div class="card status-bad">Выбраны одинаковые снимки.</div>`;
    return;
  }
  const details = await withOperation("Сравнение снимков", () => call(() => api.CompareSnapshots(base, candidate)));
  if (!details) return;
  renderComparison(details);
}

function renderComparison(details: any) {
  const node = $("compare-result");
  const summary = (label: string, item: any) =>
    `<tr><td>${esc(label)}</td><td><code>${esc(item.Snapshot)}</code></td><td>${item.Valid}/${item.Planned}</td>
     <td>${item.MedianTime.toFixed(6)}</td><td>${item.MedianGoodput.toFixed(6)}</td></tr>`;
  let rows = "";
  for (const condition of details.Conditions || []) {
    if (condition.verdict === "совпадает") continue;
    rows += `<tr><td>${esc(condition.field)}</td><td>${esc(condition.base || "—")}</td>
      <td>${esc(condition.candidate || "—")}</td><td>${esc(condition.verdict)}</td></tr>`;
  }
  node.innerHTML = `<div class="card">
    <h3>Сравнение</h3>
    <table><thead><tr><th>Снимок</th><th>ID</th><th>Зачёт</th><th>Медиана времени, с</th><th>Медиана скорости, Мбит/с</th></tr></thead>
    <tbody>${summary("Базовый", details.Base)}${summary("Новый", details.Candidate)}</tbody></table>
    <p><strong>Условия:</strong> ${esc(details.Verdict)}</p>
    <table><thead><tr><th>Параметр</th><th>Базовый</th><th>Новый</th><th>Вердикт</th></tr></thead><tbody>${rows || `<tr><td colspan="4" class="muted">Существенных различий не найдено.</td></tr>`}</tbody></table>
    <div class="actions">
      <button class="link" id="open-compare-html">Открыть compare.html</button>
      <button class="link" id="open-compare-csv">Открыть compare.csv</button>
    </div>
    <div class="muted">${esc(details.Result.Path)}</div>
  </div>`;
  $("open-compare-html").addEventListener("click", () => void openPath(details.HTML));
  $("open-compare-csv").addEventListener("click", () => void openPath(details.CSV));
  setPill("Сравнение готово", "success");
}

function showTab(tab: string) {
  document.querySelectorAll<HTMLButtonElement>(".tabs button").forEach((item) => item.classList.toggle("active", item.dataset.tab === tab));
  document.querySelectorAll(".tab").forEach((item) => item.classList.toggle("active", item.id === `tab-${tab}`));
}

function bindTabs() {
  document.querySelectorAll<HTMLButtonElement>(".tabs button").forEach((button) => {
    button.addEventListener("click", () => showTab(button.dataset.tab!));
  });
}

function bindActions() {
  $("refresh").addEventListener("click", () => void loadProjects());
  $<HTMLSelectElement>("project-select").addEventListener("change", (event) => {
    state.project = (event.target as HTMLSelectElement).value;
    resetHistory();
    $("prepare-summary").textContent = "";
    $("demo-summary").textContent = "";
    setPill("Готовность не проверена", "idle");
    renderRoles();
    void loadSeries();
    void loadSnapshots();
  });
  $("env-check").addEventListener("click", () => void runEnvironment());
  $("prepare").addEventListener("click", () => void runPrepare());
  $("inspect").addEventListener("click", () => void runInspect());
  $("down").addEventListener("click", () => void runDown());
  $("demo-start").addEventListener("click", () => void runDemo());
  $("plan-validate").addEventListener("click", () => void validatePlan());
  $("plan-run").addEventListener("click", () => void runCustom());
  $("status").addEventListener("click", () => void seriesStatus());
  $("stop").addEventListener("click", () => void seriesStop());
  $("resume").addEventListener("click", () => void seriesResume());
  $("report").addEventListener("click", () => void seriesReport());
  $("compare-start").addEventListener("click", () => void compareSnapshots());
  $("active-status").addEventListener("click", async () => {
    const active = state.active;
    if (!active || active.project !== state.project) return;
    showTab("history");
    await loadSeries();
    await selectSeries(active.series);
  });
  $("active-stop").addEventListener("click", () => {
    if (state.active) void seriesStop(state.active.project, state.active.series);
  });
  $("cancel").addEventListener("click", async () => {
    const cancelled = await api.Cancel();
    if (cancelled) {
      setPill("Отмена запрошена", "stop");
      $("operation-text").textContent = "Запрошена отмена. Дождитесь результата операции.";
    }
  });
  window.runtime?.EventsOn("core-event", (event: any) => {
    logEvent(`${event.kind}: ${event.message}`);
    if (state.busy && event.project && event.series) {
      state.active = { project: event.project, series: event.series, attempt: event.attempt ?? "" };
      renderActiveSeries();
    }
  });
  window.runtime?.EventsOn("close-blocked", () => {
    $("operation-error").textContent = "Окно можно закрыть после завершения операции.";
    $("operation-error").hidden = false;
  });
}

bindTabs();
bindActions();
void init();
