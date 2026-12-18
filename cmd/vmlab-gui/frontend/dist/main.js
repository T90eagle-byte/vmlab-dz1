(() => {
  // cmd/vmlab-gui/frontend/src/main.ts
  var api = window.go.gui.Adapter;
  var state = {
    defaults: null,
    projects: [],
    plans: [],
    series: [],
    snapshots: [],
    project: "",
    seriesId: "",
    detail: null,
    busy: false,
    active: null
  };
  function $(id) {
    return document.getElementById(id);
  }
  function esc(value) {
    return String(value ?? "").replace(/[&<>"']/g, (ch) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[ch]);
  }
  function errText(error) {
    if (!error) return "\u043D\u0435\u0438\u0437\u0432\u0435\u0441\u0442\u043D\u0430\u044F \u043E\u0448\u0438\u0431\u043A\u0430";
    if (typeof error === "string") return error;
    if (error instanceof Error) return error.message;
    try {
      return JSON.stringify(error);
    } catch {
      return String(error);
    }
  }
  function setPill(text, kind) {
    const pill = $("state-pill");
    pill.textContent = text;
    pill.className = `pill ${kind}`;
  }
  function setBusy(busy, label = "") {
    state.busy = busy;
    document.querySelectorAll("button.op").forEach((button) => {
      button.disabled = busy;
    });
    $("project-select").disabled = busy;
    $("refresh").disabled = busy;
    $("cancel").hidden = !busy;
    if (!busy) {
      state.active = null;
      renderActiveSeries();
    }
    $("operation-text").textContent = busy ? `\u0412\u044B\u043F\u043E\u043B\u043D\u044F\u0435\u0442\u0441\u044F: ${label}` : "";
    if (busy) setPill("\u0412\u044B\u043F\u043E\u043B\u043D\u044F\u0435\u0442\u0441\u044F", "running");
  }
  function renderActiveSeries() {
    const active = state.active;
    $("active-series").textContent = active ? `\u0421\u0435\u0440\u0438\u044F ${active.series}${active.attempt ? ` \xB7 \u043F\u043E\u043F\u044B\u0442\u043A\u0430 ${active.attempt}` : ""}` : "";
    $("active-status").hidden = !active;
    $("active-stop").hidden = !active;
  }
  function logEvent(text) {
    const log = $("event-log");
    const stamp = (/* @__PURE__ */ new Date()).toLocaleTimeString("ru-RU");
    log.textContent += `[${stamp}] ${text}
`;
    log.scrollTop = log.scrollHeight;
  }
  function showSummary(id, html, error = false) {
    const node = $(id);
    node.innerHTML = `<div class="${error ? "error" : "ok"}">${html}</div>`;
    if (error) setPill("\u041E\u0448\u0438\u0431\u043A\u0430", "error");
  }
  async function withOperation(label, call2) {
    if (state.busy) {
      logEvent("\u041E\u043F\u0435\u0440\u0430\u0446\u0438\u044F \u0443\u0436\u0435 \u0432\u044B\u043F\u043E\u043B\u043D\u044F\u0435\u0442\u0441\u044F; \u043F\u043E\u0432\u0442\u043E\u0440\u043D\u044B\u0439 \u0437\u0430\u043F\u0443\u0441\u043A \u043E\u0442\u043A\u043B\u043E\u043D\u0451\u043D.");
      return void 0;
    }
    setBusy(true, label);
    $("operation-error").hidden = true;
    logEvent(`\u25B6 ${label}`);
    try {
      const result = await call2();
      logEvent(`\u2714 ${label}: \u0443\u0441\u043F\u0435\u0445`);
      setPill("\u0423\u0441\u043F\u0435\u0445", "success");
      return result;
    } catch (error) {
      logEvent(`\u2716 ${label}: ${errText(error)}`);
      setPill("\u041E\u0448\u0438\u0431\u043A\u0430", "error");
      $("operation-error").textContent = errText(error);
      $("operation-error").hidden = false;
      return void 0;
    } finally {
      setBusy(false);
      void loadSeries();
      void loadSnapshots();
    }
  }
  async function call(fn) {
    return await fn();
  }
  function formPlan() {
    return {
      delay_ms: Number($("plan-delay").value),
      rate_mbps: Number($("plan-rate").value),
      loss_pct: Number($("plan-loss").value),
      repeats: Number($("plan-repeats").value),
      random_seed: Number($("plan-seed").value),
      run_timeout_s: Number($("plan-timeout").value),
      parallelism: 1,
      quality_profile: "validated-local-v1"
    };
  }
  async function init() {
    try {
      state.defaults = await api.Defaults();
      $("root-path").textContent = state.defaults.Root;
      $("config-path").value = state.defaults.Config;
      $("build-script").value = state.defaults.BuildScript;
      $("scenario-file").value = state.defaults.Scenario;
      $("demo-rtt").value = "";
      state.plans = await api.Plans() ?? [];
      fillPlanSelect("demo-control", state.defaults.ControlPlan);
      fillPlanSelect("demo-a", state.defaults.SeriesAPlan);
      fillPlanSelect("demo-b", state.defaults.SeriesBPlan);
      await loadProjects();
    } catch (error) {
      setPill("\u041E\u0448\u0438\u0431\u043A\u0430 \u0437\u0430\u043F\u0443\u0441\u043A\u0430", "error");
      showSummary("prepare-summary", esc(errText(error)), true);
    }
  }
  function fillPlanSelect(id, preferred) {
    const select = $(id);
    select.innerHTML = "";
    for (const plan of state.plans) {
      const option = document.createElement("option");
      option.value = plan.Path;
      const delay = plan.Plan?.channel_delay_one_way_ms?.[0];
      const repeats = plan.Plan?.repeats;
      option.textContent = plan.Error ? `${plan.Name} (\u043E\u0448\u0438\u0431\u043A\u0430)` : `${plan.Name} \u2014 ${delay} \u043C\u0441, ${repeats} \u043F\u043E\u0432\u0442.`;
      if (plan.Error) option.disabled = true;
      select.appendChild(option);
    }
    if (preferred) select.value = preferred;
  }
  async function loadProjects(preferred = state.project) {
    state.projects = await api.Projects() ?? [];
    const select = $("project-select");
    select.innerHTML = "";
    if (state.projects.length === 0) {
      const option = document.createElement("option");
      option.textContent = "\u041D\u0435\u0442 \u043F\u043E\u0434\u0433\u043E\u0442\u043E\u0432\u043B\u0435\u043D\u043D\u044B\u0445 \u043F\u0440\u043E\u0435\u043A\u0442\u043E\u0432";
      option.value = "";
      select.appendChild(option);
      state.project = "";
      renderRoles();
      return;
    }
    for (const project2 of state.projects) {
      const option = document.createElement("option");
      option.value = project2.Name;
      option.textContent = `${project2.Name} (${project2.Series} \u0441\u0435\u0440\u0438\u0439)`;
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
    $("series-id").textContent = "\u0421\u0435\u0440\u0438\u044F \u043D\u0435 \u0432\u044B\u0431\u0440\u0430\u043D\u0430";
    $("series-summary").textContent = "";
    $("compare-result").textContent = "";
    renderDetail();
  }
  function renderRoles(guests) {
    const body = $("roles-table").querySelector("tbody");
    body.innerHTML = "";
    const project = state.projects.find((item) => item.Name === state.project);
    if (!project) {
      body.innerHTML = `<tr><td colspan="4" class="muted">\u041F\u0440\u043E\u0435\u043A\u0442 \u043D\u0435 \u0432\u044B\u0431\u0440\u0430\u043D.</td></tr>`;
      return;
    }
    for (const machine of project.Machines) {
      const status = guests?.find((guest) => guest.role === machine.role);
      const row = document.createElement("tr");
      row.innerHTML = `<td>${esc(machine.role)}</td><td>${esc(machine.uuid)}</td>
      <td>${esc(project.Ports[machine.role] ?? "\u2014")}</td>
      <td>${status ? `<span class="status-ok">SSH \u0433\u043E\u0442\u043E\u0432</span>` : `<span class="muted">\u043D\u0435 \u043F\u0440\u043E\u0432\u0435\u0440\u044F\u043B\u0441\u044F</span>`}</td>`;
      body.appendChild(row);
    }
  }
  async function loadSeries() {
    if (!state.project) {
      state.series = [];
      renderSeries();
      return;
    }
    try {
      const project = state.project;
      const series = await api.Series(project);
      if (state.project !== project) return;
      state.series = series ?? [];
    } catch (error) {
      state.series = [];
      logEvent(`\u0418\u0441\u0442\u043E\u0440\u0438\u044F: ${errText(error)}`);
    }
    renderSeries();
  }
  function renderSeries() {
    const body = $("series-table").querySelector("tbody");
    body.innerHTML = "";
    if (state.series.length === 0) {
      body.innerHTML = `<tr><td colspan="5" class="muted">\u0421\u0435\u0440\u0438\u0439 \u043F\u043E\u043A\u0430 \u043D\u0435\u0442.</td></tr>`;
      return;
    }
    for (const series of state.series) {
      const row = document.createElement("tr");
      row.innerHTML = `<td><button class="link"><code>${esc(series.ID)}</code></button></td>
      <td>${esc(series.Plan.channel_delay_one_way_ms?.[0] ?? "\u2014")}</td>
      <td>${esc(series.Plan.repeats)}</td>
      <td>${esc(series.Valid)} / ${esc(series.Runs)}</td>
      <td>${esc(series.CreatedAt || "\u2014")}</td>`;
      row.onclick = () => {
        void selectSeries(series.ID);
      };
      if (series.ID === state.seriesId) row.classList.add("selected");
      body.appendChild(row);
    }
  }
  async function selectSeries(seriesId) {
    if (seriesId !== state.seriesId) $("attempt-files").textContent = "\u0412\u044B\u0431\u0435\u0440\u0438\u0442\u0435 \u043F\u043E\u043F\u044B\u0442\u043A\u0443 \u0438\u043B\u0438 \u0441\u043D\u0438\u043C\u043E\u043A.";
    state.seriesId = seriesId;
    renderSeries();
    $("series-id").textContent = `\u0421\u0435\u0440\u0438\u044F ${seriesId}`;
    await refreshDetail();
  }
  async function refreshDetail() {
    if (!state.project || !state.seriesId) {
      state.detail = null;
      renderDetail();
      return;
    }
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
    const attemptsBody = $("attempts-table").querySelector("tbody");
    const reportsBody = $("reports-table").querySelector("tbody");
    attemptsBody.innerHTML = "";
    reportsBody.innerHTML = "";
    if (!state.detail) {
      $("effective-table").querySelector("tbody").textContent = "";
      attemptsBody.innerHTML = `<tr><td colspan="6" class="muted">\u0421\u0435\u0440\u0438\u044F \u043D\u0435 \u0432\u044B\u0431\u0440\u0430\u043D\u0430.</td></tr>`;
      reportsBody.innerHTML = `<tr><td colspan="3" class="muted">\u0421\u043D\u0438\u043C\u043A\u043E\u0432 \u043D\u0435\u0442.</td></tr>`;
      $("attempt-files").textContent = "\u0412\u044B\u0431\u0435\u0440\u0438\u0442\u0435 \u043F\u043E\u043F\u044B\u0442\u043A\u0443.";
      return;
    }
    const detail = state.detail;
    const attempts = detail.Attempts ?? [];
    const reports = detail.Reports ?? [];
    if (attempts.length === 0) {
      attemptsBody.innerHTML = `<tr><td colspan="6" class="muted">\u041F\u043E\u043F\u044B\u0442\u043E\u043A \u043D\u0435\u0442.</td></tr>`;
    }
    for (const attempt of attempts) {
      const row = document.createElement("tr");
      row.innerHTML = `<td>${esc(attempt.Repeat)}</td><td><code>${esc(attempt.ID)}</code></td>
      <td><span class="badge ${esc(attempt.Status)}">${esc(attempt.Status)}</span></td>
      <td>${esc(attempt.StartedAt)}</td><td>${esc(attempt.Reason)}</td>
      <td><button class="link" data-attempt="${esc(attempt.ID)}">\u041F\u043E\u043A\u0430\u0437\u0430\u0442\u044C \u0444\u0430\u0439\u043B\u044B</button></td>`;
      row.querySelector("button").addEventListener("click", () => {
        void showAttemptFiles(attempt.ID);
      });
      attemptsBody.appendChild(row);
    }
    for (const report of reports) {
      const row = document.createElement("tr");
      row.innerHTML = `<td><code>${esc(report.ID)}</code></td><td>${esc(report.Version)}</td>
      <td><button class="link" data-report="${esc(report.ID)}">\u041E\u0442\u043A\u0440\u044B\u0442\u044C \u043C\u0430\u0442\u0435\u0440\u0438\u0430\u043B\u044B</button></td>`;
      row.querySelector("button").addEventListener("click", () => {
        void showReportFiles(report.ID);
      });
      reportsBody.appendChild(row);
    }
    if (reports.length === 0) {
      reportsBody.innerHTML = `<tr><td colspan="3" class="muted">\u0421\u043D\u0438\u043C\u043A\u043E\u0432 \u043E\u0442\u0447\u0451\u0442\u043E\u0432 \u043D\u0435\u0442.</td></tr>`;
    }
    const runs = detail.Snapshot?.Runs || [];
    const valid = runs.filter((run) => run.Attempt).length;
    const planned = detail.Plan.repeats;
    showSummary("series-summary", `\u041F\u0440\u0438\u043D\u044F\u0442\u043E ${valid} \u0438\u0437 ${planned} \u043F\u043E\u0432\u0442\u043E\u0440\u043E\u0432. \u0421\u043D\u0438\u043C\u043A\u043E\u0432: ${reports.length}.`, false);
    renderEffective(runs, detail.Plan);
  }
  async function showAttemptFiles(attemptId) {
    try {
      const files = await api.AttemptFiles(state.project, attemptId);
      const available = files.filter((file) => file.Available);
      const missing = files.filter((file) => !file.Available);
      const node = $("attempt-files");
      node.innerHTML = `<div>\u041F\u043E\u043F\u044B\u0442\u043A\u0430 <code>${esc(attemptId)}</code></div>`;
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
        tail.textContent = `\u041E\u0442\u0441\u0443\u0442\u0441\u0442\u0432\u0443\u044E\u0442: ${missing.map((file) => file.Name).join(", ")}`;
        node.appendChild(tail);
      }
    } catch (error) {
      showSummary("attempt-files", esc(errText(error)), true);
    }
  }
  async function showReportFiles(reportId) {
    try {
      const files = await api.ReportFiles(state.project, reportId);
      const node = $("attempt-files");
      node.innerHTML = `<div>\u0421\u043D\u0438\u043C\u043E\u043A <code>${esc(reportId)}</code></div>`;
      for (const file of files) {
        if (!file.Available) {
          const span = document.createElement("div");
          span.className = "muted";
          span.textContent = `${file.Name}: \u043E\u0442\u0441\u0443\u0442\u0441\u0442\u0432\u0443\u0435\u0442`;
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
  function renderEffective(runs, plan) {
    const body = $("effective-table").querySelector("tbody");
    body.innerHTML = "";
    const accepted = runs.filter((run) => run.Attempt);
    const planned = {
      delay_ms: plan.channel_delay_one_way_ms?.[0] ?? 0,
      rate_mbps: plan.channel_rate_mbps?.[0] ?? 10,
      loss_pct: plan.loss_per_direction_pct?.[0] ?? 0,
      seed: plan.random_seed
    };
    const expected = [
      ["\u0417\u0430\u0434\u0435\u0440\u0436\u043A\u0430, \u043C\u0441", String(planned.delay_ms), (run) => String(run.Conditions?.delay_ms ?? "")],
      ["\u0421\u043A\u043E\u0440\u043E\u0441\u0442\u044C, \u041C\u0431\u0438\u0442/\u0441", String(planned.rate_mbps), (run) => {
        const bps = Number(run.Conditions?.rate_bps ?? 0);
        return bps ? String(bps / 1e6) : "";
      }],
      ["\u041F\u043E\u0442\u0435\u0440\u0438, %", String(planned.loss_pct), (run) => String(run.Conditions?.loss_percent ?? "")],
      ["random_seed", String(planned.seed), (run) => String(run.Conditions?.seed ?? "")]
    ];
    for (const [label, planned2, read] of expected) {
      const actual = accepted.map(read).filter((value) => value !== "");
      const unique = Array.from(new Set(actual));
      const cell = unique.length === 0 ? "\u043D\u0435\u0442 \u0434\u0430\u043D\u043D\u044B\u0445" : unique.join(" | ");
      const matched = actual.length === accepted.length && unique.length === 1 && unique[0] === planned2;
      const row = document.createElement("tr");
      row.innerHTML = `<td>${esc(label)}</td><td>${esc(planned2)}</td><td>${esc(cell)}</td>
      <td>${unique.some((value) => value !== planned2) ? `<span class="status-bad">\u0440\u0430\u0441\u0445\u043E\u0434\u0438\u0442\u0441\u044F</span>` : matched ? `<span class="status-ok">\u0441\u043E\u0432\u043F\u0430\u0434\u0430\u0435\u0442</span>` : `<span class="muted">\u043D\u0435 \u043F\u043E\u0434\u0442\u0432\u0435\u0440\u0436\u0434\u0435\u043D\u043E</span>`}</td>`;
      body.appendChild(row);
    }
    const repeats = document.createElement("tr");
    repeats.innerHTML = `<td>\u041F\u043E\u0432\u0442\u043E\u0440\u044B</td><td>${esc(plan.repeats)}</td><td colspan="2">${accepted.length} \u0437\u0430\u0447\u0442\u0435\u043D\u043E \u043F\u043E \u0440\u0435\u0437\u0443\u043B\u044C\u0442\u0430\u0442\u0430\u043C \u0441\u0435\u0440\u0438\u0438</td>`;
    body.appendChild(repeats);
  }
  async function loadSnapshots() {
    if (!state.project) {
      state.snapshots = [];
      fillSnapshotSelects();
      return;
    }
    try {
      const project = state.project;
      const snapshots = await api.Snapshots(project);
      if (state.project !== project) return;
      state.snapshots = snapshots ?? [];
    } catch (error) {
      state.snapshots = [];
      logEvent(`\u0421\u043D\u0438\u043C\u043A\u0438: ${errText(error)}`);
    }
    fillSnapshotSelects();
  }
  function snapshotLabel(snapshot) {
    const delay = snapshot.Plan?.channel_delay_one_way_ms?.[0] ?? "?";
    const repeats = snapshot.Plan?.repeats ?? "?";
    return `\u0441\u0435\u0440\u0438\u044F ${snapshot.Series.slice(0, 8)} \xB7 ${delay} \u043C\u0441 \xB7 ${repeats} \u043F\u043E\u0432\u0442. \xB7 ${snapshot.ID.slice(0, 8)}`;
  }
  function fillSnapshotSelects() {
    for (const [id, fallback] of [["compare-base", 1], ["compare-candidate", 0]]) {
      const select = $(id);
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
  async function openPath(path) {
    try {
      await api.OpenPath(state.project, path);
    } catch (error) {
      logEvent(`\u041D\u0435 \u0443\u0434\u0430\u043B\u043E\u0441\u044C \u043E\u0442\u043A\u0440\u044B\u0442\u044C ${path}: ${errText(error)}`);
    }
  }
  async function runEnvironment() {
    const status = await withOperation("\u041F\u0440\u043E\u0432\u0435\u0440\u043A\u0430 \u043E\u043A\u0440\u0443\u0436\u0435\u043D\u0438\u044F", () => call(() => api.Environment(
      $("config-path").value,
      $("build-script").value,
      $("scenario-file").value
    )));
    if (!status) return;
    renderRoles();
    showSummary(
      "prepare-summary",
      `\u041F\u0440\u043E\u0435\u043A\u0442: ${esc(status.Project)}
VBoxManage: ${esc(status.VBoxManage)}
TShark: ${esc(status.TShark)}
\u041F\u043E\u0440\u0442\u044B: ${Object.entries(status.Ports || {}).map(([role, port]) => `${role}=${port}`).join(", ")}
\u041F\u0440\u0435\u0434\u0443\u043F\u0440\u0435\u0436\u0434\u0435\u043D\u0438\u044F: ${esc((status.Warnings || []).join("; ") || "\u043D\u0435\u0442")}`
    );
    setPill("\u041E\u043A\u0440\u0443\u0436\u0435\u043D\u0438\u0435 \u043F\u0440\u043E\u0432\u0435\u0440\u0435\u043D\u043E", "ready");
  }
  async function runPrepare() {
    const result = await withOperation("\u041F\u043E\u0434\u0433\u043E\u0442\u043E\u0432\u043A\u0430 \u0441\u0442\u0435\u043D\u0434\u0430", () => call(() => api.Prepare(
      $("config-path").value,
      $("build-script").value,
      $("scenario-file").value
    )));
    if (!result) return;
    await loadProjects(result.Project);
    renderRoles(result.Guests);
    showSummary(
      "prepare-summary",
      `\u041F\u0440\u043E\u0435\u043A\u0442: ${esc(result.Project)}
SSH: ${result.Guests.map((guest) => `${guest.role}:${guest.ssh_port}`).join(", ")}
\u041C\u043E\u0434\u0435\u043B\u044C: ${esc(result.Model.Version)} ${esc(result.Model.BuildType)} ${result.Model.Reused ? "(\u043F\u0435\u0440\u0435\u0438\u0441\u043F\u043E\u043B\u044C\u0437\u043E\u0432\u0430\u043D\u0430)" : "(\u0441\u043E\u0431\u0440\u0430\u043D\u0430)"}
CA: ${esc(result.CA.ClientSHA256)} (\u0441\u043E\u0432\u043F\u0430\u0434\u0430\u0435\u0442: ${result.CA.Match})
Payload: ${result.Payload.Size} \u0431\u0430\u0439\u0442, SHA-256 ${esc(result.Payload.SHA256)}
\u0416\u0443\u0440\u043D\u0430\u043B: ${esc(result.LogPath)}`
    );
    setPill("\u0421\u0442\u0435\u043D\u0434 \u043F\u043E\u0434\u0433\u043E\u0442\u043E\u0432\u043B\u0435\u043D", "ready");
  }
  async function runInspect() {
    if (!state.project) return;
    const guests = await withOperation("\u041F\u0440\u043E\u0432\u0435\u0440\u043A\u0430 SSH", () => call(() => api.Inspect(state.project)));
    if (!guests) return;
    renderRoles(guests);
    showSummary("prepare-summary", esc(guests.map((guest) => `${guest.role}: ${guest.hostname} \xB7 SSH ${guest.ssh} \xB7 \u043F\u043E\u0440\u0442 ${guest.ssh_port}`).join("\n")));
    setPill("SSH \u0433\u043E\u0442\u043E\u0432", "ready");
  }
  async function runDown() {
    if (!state.project) return;
    const ok = await withOperation("\u0412\u044B\u043A\u043B\u044E\u0447\u0435\u043D\u0438\u0435 \u0441\u0442\u0435\u043D\u0434\u0430", async () => {
      await api.Down(state.project);
      return true;
    });
    if (!ok) return;
    renderRoles();
    showSummary("prepare-summary", "\u041A\u043B\u043E\u043D\u044B \u0448\u0442\u0430\u0442\u043D\u043E \u0432\u044B\u043A\u043B\u044E\u0447\u0435\u043D\u044B. \u0420\u0435\u0437\u0443\u043B\u044C\u0442\u0430\u0442\u044B \u0441\u043E\u0445\u0440\u0430\u043D\u0435\u043D\u044B.");
    setPill("\u0421\u0442\u0435\u043D\u0434 \u0432\u044B\u043A\u043B\u044E\u0447\u0435\u043D", "ready");
  }
  async function runDemo() {
    if (!state.project) {
      showSummary("prepare-summary", "\u041F\u0440\u043E\u0435\u043A\u0442 \u043D\u0435 \u0432\u044B\u0431\u0440\u0430\u043D.", true);
      return;
    }
    const result = await withOperation("\u0414\u0435\u043C\u043E\u043D\u0441\u0442\u0440\u0430\u0446\u0438\u044F", () => call(() => api.Demo(
      state.project,
      $("demo-control").value,
      $("demo-a").value,
      $("demo-b").value,
      $("demo-rtt").value
    )));
    if (!result) return;
    const line = (label, series) => `${label}: \u0441\u0435\u0440\u0438\u044F ${series.Series}, \u0441\u043D\u0438\u043C\u043E\u043A ${series.Snapshot}, ${series.Valid}/${series.Planned}, \u0432\u0440\u0435\u043C\u044F ${series.MedianTime.toFixed(6)} \u0441, \u0441\u043A\u043E\u0440\u043E\u0441\u0442\u044C ${series.MedianGoodput.toFixed(6)} \u041C\u0431\u0438\u0442/\u0441`;
    showSummary(
      "demo-summary",
      `${line("\u041A\u043E\u043D\u0442\u0440\u043E\u043B\u044C", result.Control)}
${line("A", result.A)}
${line("B", result.B)}
\u0423\u0441\u043B\u043E\u0432\u0438\u044F: ${esc(result.Conditions)}
\u0421\u0440\u0430\u0432\u043D\u0435\u043D\u0438\u0435: ${esc(result.Comparison.Path)}
\u041E\u0442\u0447\u0451\u0442\u044B: ${esc(result.Control.Path)}; ${esc(result.A.Path)}; ${esc(result.B.Path)}`
    );
    setPill("\u0414\u0435\u043C\u043E\u043D\u0441\u0442\u0440\u0430\u0446\u0438\u044F \u0437\u0430\u0432\u0435\u0440\u0448\u0435\u043D\u0430", "success");
    await loadProjects();
  }
  async function validatePlan() {
    const message = await api.ValidatePlan(formPlan());
    const node = $("plan-check");
    node.innerHTML = message ? `<div class="error">${esc(message)}</div>` : `<div class="ok">\u041F\u043B\u0430\u043D \u0434\u043E\u043F\u0443\u0441\u0442\u0438\u043C \u0434\u043B\u044F validated-local-v1.</div>`;
    if (message) setPill("\u041F\u043B\u0430\u043D \u043E\u0442\u043A\u043B\u043E\u043D\u0451\u043D", "error");
  }
  async function runCustom() {
    if (!state.project) return;
    const message = await api.ValidatePlan(formPlan());
    if (message) {
      showSummary("plan-check", esc(message), true);
      return;
    }
    const result = await withOperation("\u041F\u043E\u043B\u044C\u0437\u043E\u0432\u0430\u0442\u0435\u043B\u044C\u0441\u043A\u0438\u0439 \u044D\u043A\u0441\u043F\u0435\u0440\u0438\u043C\u0435\u043D\u0442", () => call(() => api.Run(state.project, formPlan())));
    if (!result) return;
    state.seriesId = result.Series;
    showSummary("plan-check", `\u0421\u0435\u0440\u0438\u044F ${esc(result.Series)} \u0437\u0430\u0432\u0435\u0440\u0448\u0435\u043D\u0430.`);
    await loadSeries();
    await selectSeries(result.Series);
    setPill("\u0421\u0435\u0440\u0438\u044F \u0432\u044B\u043F\u043E\u043B\u043D\u0435\u043D\u0430", "success");
  }
  async function seriesStatus() {
    if (!state.project || !state.seriesId) return;
    try {
      const snapshot = await api.Status(state.project, state.seriesId);
      const valid = (snapshot.Runs || []).filter((run) => run.Attempt).length;
      showSummary("series-summary", `\u0421\u0442\u0430\u0442\u0443\u0441 \u043F\u0440\u043E\u0447\u0438\u0442\u0430\u043D: \u043F\u0440\u0438\u043D\u044F\u0442\u043E ${valid} \u0438\u0437 ${snapshot.Plan?.repeats ?? "?"}.`);
      await refreshDetail();
      const attempts = state.detail?.Attempts || [];
      const latest = attempts[attempts.length - 1];
      if (latest?.Status === "cancelled") {
        setPill("\u041E\u0441\u0442\u0430\u043D\u043E\u0432\u043A\u0430 \u043F\u043E\u0434\u0442\u0432\u0435\u0440\u0436\u0434\u0435\u043D\u0430", "success");
      } else if (latest?.Status === "interrupted") {
        setPill("\u0421\u0431\u043E\u0440 \u043F\u0440\u0435\u0440\u0432\u0430\u043D", "error");
      }
    } catch (error) {
      showSummary("series-summary", esc(errText(error)), true);
    }
  }
  async function seriesStop(project = state.project, series = state.seriesId) {
    if (!project || !series) return;
    try {
      await api.Stop(project, series);
      setPill("\u0417\u0430\u043F\u0440\u043E\u0448\u0435\u043D\u0430 \u043E\u0441\u0442\u0430\u043D\u043E\u0432\u043A\u0430", "stop");
      $("operation-text").textContent = "\u0417\u0430\u043F\u0440\u043E\u0441 \u043E\u0441\u0442\u0430\u043D\u043E\u0432\u043A\u0438 \u043E\u0442\u043F\u0440\u0430\u0432\u043B\u0435\u043D. \u041F\u0440\u043E\u0432\u0435\u0440\u044C\u0442\u0435 \u0441\u0442\u0430\u0442\u0443\u0441 \u0441\u0435\u0440\u0438\u0438.";
    } catch (error) {
      showSummary("series-summary", esc(errText(error)), true);
      $("operation-error").textContent = errText(error);
      $("operation-error").hidden = false;
    }
  }
  async function seriesResume() {
    if (!state.project || !state.seriesId) return;
    const result = await withOperation("\u0412\u043E\u0437\u043E\u0431\u043D\u043E\u0432\u043B\u0435\u043D\u0438\u0435 \u0441\u0435\u0440\u0438\u0438", () => call(() => api.Resume(state.project, state.seriesId)));
    if (!result) return;
    showSummary("series-summary", `\u0421\u0435\u0440\u0438\u044F ${esc(result.Series)} \u0432\u043E\u0437\u043E\u0431\u043D\u043E\u0432\u043B\u0435\u043D\u0430; ID Run \u0438 \u043D\u043E\u043C\u0435\u0440 \u043F\u043E\u0432\u0442\u043E\u0440\u0430 \u0441\u043E\u0445\u0440\u0430\u043D\u0435\u043D\u044B.`);
    await refreshDetail();
  }
  async function seriesReport() {
    if (!state.project || !state.seriesId) return;
    const result = await withOperation("\u0424\u043E\u0440\u043C\u0438\u0440\u043E\u0432\u0430\u043D\u0438\u0435 \u043E\u0442\u0447\u0451\u0442\u0430", () => call(() => api.Report(
      state.project,
      state.seriesId,
      $("history-rtt").value
    )));
    if (!result) return;
    showSummary("series-summary", `\u0421\u043D\u0438\u043C\u043E\u043A ${esc(result.Snapshot)} \u0441\u0444\u043E\u0440\u043C\u0438\u0440\u043E\u0432\u0430\u043D.
${esc(result.Path)}`);
    await loadSnapshots();
    await refreshDetail();
  }
  async function compareSnapshots() {
    const base = $("compare-base").value;
    const candidate = $("compare-candidate").value;
    if (!base || !candidate) {
      $("compare-result").innerHTML = `<div class="card muted">\u041D\u0443\u0436\u043D\u044B \u0434\u0432\u0430 \u0441\u043E\u0445\u0440\u0430\u043D\u0451\u043D\u043D\u044B\u0445 \u0441\u043D\u0438\u043C\u043A\u0430.</div>`;
      return;
    }
    if (base === candidate) {
      $("compare-result").innerHTML = `<div class="card status-bad">\u0412\u044B\u0431\u0440\u0430\u043D\u044B \u043E\u0434\u0438\u043D\u0430\u043A\u043E\u0432\u044B\u0435 \u0441\u043D\u0438\u043C\u043A\u0438.</div>`;
      return;
    }
    const details = await withOperation("\u0421\u0440\u0430\u0432\u043D\u0435\u043D\u0438\u0435 \u0441\u043D\u0438\u043C\u043A\u043E\u0432", () => call(() => api.CompareSnapshots(base, candidate)));
    if (!details) return;
    renderComparison(details);
  }
  function renderComparison(details) {
    const node = $("compare-result");
    const summary = (label, item) => `<tr><td>${esc(label)}</td><td><code>${esc(item.Snapshot)}</code></td><td>${item.Valid}/${item.Planned}</td>
     <td>${item.MedianTime.toFixed(6)}</td><td>${item.MedianGoodput.toFixed(6)}</td></tr>`;
    let rows = "";
    for (const condition of details.Conditions || []) {
      if (condition.verdict === "\u0441\u043E\u0432\u043F\u0430\u0434\u0430\u0435\u0442") continue;
      rows += `<tr><td>${esc(condition.field)}</td><td>${esc(condition.base || "\u2014")}</td>
      <td>${esc(condition.candidate || "\u2014")}</td><td>${esc(condition.verdict)}</td></tr>`;
    }
    node.innerHTML = `<div class="card">
    <h3>\u0421\u0440\u0430\u0432\u043D\u0435\u043D\u0438\u0435</h3>
    <table><thead><tr><th>\u0421\u043D\u0438\u043C\u043E\u043A</th><th>ID</th><th>\u0417\u0430\u0447\u0451\u0442</th><th>\u041C\u0435\u0434\u0438\u0430\u043D\u0430 \u0432\u0440\u0435\u043C\u0435\u043D\u0438, \u0441</th><th>\u041C\u0435\u0434\u0438\u0430\u043D\u0430 \u0441\u043A\u043E\u0440\u043E\u0441\u0442\u0438, \u041C\u0431\u0438\u0442/\u0441</th></tr></thead>
    <tbody>${summary("\u0411\u0430\u0437\u043E\u0432\u044B\u0439", details.Base)}${summary("\u041D\u043E\u0432\u044B\u0439", details.Candidate)}</tbody></table>
    <p><strong>\u0423\u0441\u043B\u043E\u0432\u0438\u044F:</strong> ${esc(details.Verdict)}</p>
    <table><thead><tr><th>\u041F\u0430\u0440\u0430\u043C\u0435\u0442\u0440</th><th>\u0411\u0430\u0437\u043E\u0432\u044B\u0439</th><th>\u041D\u043E\u0432\u044B\u0439</th><th>\u0412\u0435\u0440\u0434\u0438\u043A\u0442</th></tr></thead><tbody>${rows || `<tr><td colspan="4" class="muted">\u0421\u0443\u0449\u0435\u0441\u0442\u0432\u0435\u043D\u043D\u044B\u0445 \u0440\u0430\u0437\u043B\u0438\u0447\u0438\u0439 \u043D\u0435 \u043D\u0430\u0439\u0434\u0435\u043D\u043E.</td></tr>`}</tbody></table>
    <div class="actions">
      <button class="link" id="open-compare-html">\u041E\u0442\u043A\u0440\u044B\u0442\u044C compare.html</button>
      <button class="link" id="open-compare-csv">\u041E\u0442\u043A\u0440\u044B\u0442\u044C compare.csv</button>
    </div>
    <div class="muted">${esc(details.Result.Path)}</div>
  </div>`;
    $("open-compare-html").addEventListener("click", () => void openPath(details.HTML));
    $("open-compare-csv").addEventListener("click", () => void openPath(details.CSV));
    setPill("\u0421\u0440\u0430\u0432\u043D\u0435\u043D\u0438\u0435 \u0433\u043E\u0442\u043E\u0432\u043E", "success");
  }
  function showTab(tab) {
    document.querySelectorAll(".tabs button").forEach((item) => item.classList.toggle("active", item.dataset.tab === tab));
    document.querySelectorAll(".tab").forEach((item) => item.classList.toggle("active", item.id === `tab-${tab}`));
  }
  function bindTabs() {
    document.querySelectorAll(".tabs button").forEach((button) => {
      button.addEventListener("click", () => showTab(button.dataset.tab));
    });
  }
  function bindActions() {
    $("refresh").addEventListener("click", () => void loadProjects());
    $("project-select").addEventListener("change", (event) => {
      state.project = event.target.value;
      resetHistory();
      $("prepare-summary").textContent = "";
      $("demo-summary").textContent = "";
      setPill("\u0413\u043E\u0442\u043E\u0432\u043D\u043E\u0441\u0442\u044C \u043D\u0435 \u043F\u0440\u043E\u0432\u0435\u0440\u0435\u043D\u0430", "idle");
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
        setPill("\u041E\u0442\u043C\u0435\u043D\u0430 \u0437\u0430\u043F\u0440\u043E\u0448\u0435\u043D\u0430", "stop");
        $("operation-text").textContent = "\u0417\u0430\u043F\u0440\u043E\u0448\u0435\u043D\u0430 \u043E\u0442\u043C\u0435\u043D\u0430. \u0414\u043E\u0436\u0434\u0438\u0442\u0435\u0441\u044C \u0440\u0435\u0437\u0443\u043B\u044C\u0442\u0430\u0442\u0430 \u043E\u043F\u0435\u0440\u0430\u0446\u0438\u0438.";
      }
    });
    window.runtime?.EventsOn("core-event", (event) => {
      logEvent(`${event.kind}: ${event.message}`);
      if (state.busy && event.project && event.series) {
        state.active = { project: event.project, series: event.series, attempt: event.attempt ?? "" };
        renderActiveSeries();
      }
    });
    window.runtime?.EventsOn("close-blocked", () => {
      $("operation-error").textContent = "\u041E\u043A\u043D\u043E \u043C\u043E\u0436\u043D\u043E \u0437\u0430\u043A\u0440\u044B\u0442\u044C \u043F\u043E\u0441\u043B\u0435 \u0437\u0430\u0432\u0435\u0440\u0448\u0435\u043D\u0438\u044F \u043E\u043F\u0435\u0440\u0430\u0446\u0438\u0438.";
      $("operation-error").hidden = false;
    });
  }
  bindTabs();
  bindActions();
  void init();
})();
