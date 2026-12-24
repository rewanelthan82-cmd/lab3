let selectedPhotoId = null;
let currentBlobUrl = null;

function formatBytes(bytes) {
  if (bytes === undefined || bytes === null) return "--";
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`;
}

function setBadge(el, status) {
  el.textContent = status || "N/A";
  el.className = "badge";
  if (status === "HIT") el.classList.add("badge-hit");
  else el.classList.add("badge-miss");
}

async function refreshStats() {
  try {
    const res = await fetch("/api/stats", { cache: "no-store" });
    const data = await res.json();

    const dirNode = data.directory_node || {};
    const storeNode = data.store_node || {};

    const dirOk = dirNode.mongodb && dirNode.mongodb.status === "ok";
    const storeOk = storeNode.status === "ok";

    const pillDir = document.getElementById("pill-dir");
    pillDir.textContent = dirOk
      ? `Directory Tier (${dirNode.node_name}): Online`
      : "Directory Tier: Degraded";
    pillDir.className = `pill ${dirOk ? "pill-ok" : "pill-err"}`;

    const pillStore = document.getElementById("pill-store");
    pillStore.textContent = storeOk
      ? `Store Tier (${storeNode.node_name}): Online`
      : "Store Tier: Unreachable";
    pillStore.className = `pill ${storeOk ? "pill-ok" : "pill-err"}`;

    const dc = dirNode.directory_cache || {};
    document.getElementById("dir-cache-stat").textContent =
      dc.status === "ok"
        ? `${dc.hits} HIT / ${dc.misses} MISS (${dc.hit_rate_pct}%)`
        : "Unavailable";
    document.getElementById("dir-cache-sub").textContent =
      dc.status === "ok"
        ? `${dc.keys} keys | ${dc.used_memory_human} | ${dc.host}`
        : dc.error || "";

    const pc = storeNode.photo_cache || {};
    document.getElementById("photo-cache-stat").textContent =
      pc.status === "ok"
        ? `${pc.hits} HIT / ${pc.misses} MISS (${pc.hit_rate_pct}%)`
        : "Unavailable";
    document.getElementById("photo-cache-sub").textContent =
      pc.status === "ok"
        ? `${pc.keys} keys | ${pc.used_memory_human} | ${pc.host}`
        : storeNode.error || pc.error || "";

    const mongo = dirNode.mongodb || {};
    document.getElementById("mongo-stat").textContent =
      mongo.status === "ok"
        ? `${mongo.active_photos} active / ${mongo.deleted_photos} deleted`
        : "Unavailable";
    document.getElementById("mongo-sub").textContent =
      mongo.status === "ok" ? `DB: ${mongo.database}` : mongo.error || "";

    document.getElementById("store-node-stat").textContent = storeOk
      ? storeNode.node_name
      : "Offline";
    document.getElementById("store-node-sub").textContent =
      storeNode.store_url || "--";
  } catch (err) {
    console.error("Failed to fetch stats:", err);
  }
}

async function loadVolumes() {
  const tbody = document.getElementById("volumes-tbody");
  try {
    const res = await fetch("/api/volumes", { cache: "no-store" });
    const data = await res.json();
    const volumes = data.volumes || [];
    if (!volumes.length) {
      tbody.innerHTML = '<tr><td colspan="8" class="muted">No volumes configured.</td></tr>';
      return;
    }
    tbody.innerHTML = volumes
      .map((v) => {
        const p = v.physical;
        const fileSize = p ? formatBytes(p.file_size_bytes) : formatBytes(v.current_size_bytes);
        const active = p ? p.active_needles : v.photo_count;
        const deleted = p ? p.deleted_needles : "--";
        const wasted = p
          ? `${formatBytes(p.deleted_bytes)} (${p.fragmentation_pct}%)`
          : "--";
        const status = v.write_enabled ? "Write-Enabled" : "Read-Only";
        return `
          <tr>
            <td><strong>#${v.volume_id}</strong></td>
            <td><code>${v.store_url}</code></td>
            <td>${fileSize}</td>
            <td>${active}</td>
            <td>${deleted}</td>
            <td>${wasted}</td>
            <td>${status}</td>
            <td>
              <button class="btn btn-secondary" onclick="compactVolume(${v.volume_id})">
                Compact
              </button>
            </td>
          </tr>
        `;
      })
      .join("");
  } catch (err) {
    tbody.innerHTML = `<tr><td colspan="8" class="muted">Failed to load volumes: ${err.message}</td></tr>`;
  }
}

async function loadGallery() {
  const gallery = document.getElementById("gallery");
  const countEl = document.getElementById("photo-count");
  try {
    const res = await fetch("/api/photos?limit=50", { cache: "no-store" });
    const data = await res.json();
    const photos = data.photos || [];
    countEl.textContent = `${photos.length} photo${photos.length === 1 ? "" : "s"}`;

    if (!photos.length) {
      gallery.innerHTML =
        '<div class="empty-state" style="grid-column: 1 / -1;">No photos stored yet. Upload an image above to get started.</div>';
      return;
    }

    gallery.innerHTML = photos
      .map(
        (p) => `
      <div class="photo-card ${selectedPhotoId === p.photo_id ? "selected" : ""}" onclick="inspectPhoto(${p.photo_id})">
        <div class="photo-thumb">
          <img src="${p.url}" alt="${p.filename}" loading="lazy" />
        </div>
        <div class="photo-meta">
          <div class="name" title="${p.filename}">${p.filename}</div>
          <div class="sub">ID ${p.photo_id} &bull; Vol ${p.volume_id} &bull; ${formatBytes(p.size_bytes)}</div>
        </div>
      </div>
    `
      )
      .join("");
  } catch (err) {
    gallery.innerHTML = `<div class="empty-state">Error loading gallery: ${err.message}</div>`;
  }
}

async function inspectPhoto(photoId) {
  selectedPhotoId = photoId;
  document.getElementById("btn-refetch").disabled = false;
  document.getElementById("btn-delete-selected").disabled = false;

  document.getElementById("inspector-empty").classList.add("hidden");
  document.getElementById("inspector-body").classList.remove("hidden");

  // Highlight selected card
  document.querySelectorAll(".photo-card").forEach((el) => el.classList.remove("selected"));

  // Step 1: Query Directory Service for photo reference URL
  const t1Start = performance.now();
  const dirRes = await fetch(`/api/photos/${photoId}`, { cache: "no-store" });
  const t1End = performance.now();

  if (!dirRes.ok) {
    alert(`Directory lookup failed (${dirRes.status})`);
    return;
  }
  const ref = await dirRes.json();
  const dirCacheHeader = dirRes.headers.get("X-Directory-Cache") || ref.directory_cache || "N/A";
  setBadge(document.getElementById("badge-dir-cache"), dirCacheHeader);
  document.getElementById("trace-dir").textContent = JSON.stringify(
    {
      endpoint: `GET /api/photos/${photoId}`,
      "X-Directory-Cache": dirCacheHeader,
      server_lookup_ms: ref.lookup_time_ms,
      client_rtt_ms: Number((t1End - t1Start).toFixed(2)),
      volume_id: ref.volume_id,
      cookie: ref.cookie,
      haystack_url: ref.url,
      direct_store_url: ref.direct_store_url,
    },
    null,
    2
  );

  // Step 2: Fetch raw object directly from Haystack Store via NGINX /store/ route
  const t2Start = performance.now();
  const storeRes = await fetch(ref.url, { cache: "no-store" });
  const blob = await storeRes.blob();
  const t2End = performance.now();

  const photoCacheHeader = storeRes.headers.get("X-Photo-Cache") || "N/A";
  setBadge(document.getElementById("badge-photo-cache"), photoCacheHeader);
  document.getElementById("trace-store").textContent = JSON.stringify(
    {
      endpoint: `GET ${ref.url}`,
      "X-Photo-Cache": photoCacheHeader,
      "X-Store-Node": storeRes.headers.get("X-Store-Node"),
      "X-Volume-Id": storeRes.headers.get("X-Volume-Id"),
      "X-Needle-Offset": storeRes.headers.get("X-Needle-Offset") || "(served from RAM cache)",
      server_lookup_ms: storeRes.headers.get("X-Lookup-Time-Ms"),
      client_rtt_ms: Number((t2End - t2Start).toFixed(2)),
      payload_bytes: blob.size,
      content_type: blob.type,
    },
    null,
    2
  );

  if (currentBlobUrl) URL.revokeObjectURL(currentBlobUrl);
  currentBlobUrl = URL.createObjectURL(blob);
  document.getElementById("inspector-img").src = currentBlobUrl;

  await refreshStats();
}

async function compactVolume(volumeId) {
  const res = await fetch(`/api/volumes/${volumeId}/compact`, { method: "POST" });
  const data = await res.json();
  if (!res.ok) {
    alert(`Compaction failed: ${data.detail || res.statusText}`);
    return;
  }
  alert(
    `Volume #${volumeId} compacted!\n` +
      `Old size: ${formatBytes(data.old_size_bytes)}\n` +
      `New size: ${formatBytes(data.new_size_bytes)}\n` +
      `Reclaimed: ${formatBytes(data.reclaimed_bytes)} (${data.reclaimed_needles} deleted needles)`
  );
  await Promise.all([loadVolumes(), refreshStats()]);
}

document.getElementById("upload-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const input = document.getElementById("photo-input");
  const btn = document.getElementById("upload-btn");
  const logBox = document.getElementById("upload-result");
  if (!input.files.length) return;

  btn.disabled = true;
  btn.textContent = "Uploading...";
  const formData = new FormData();
  formData.append("file", input.files[0]);

  try {
    const res = await fetch("/api/photos", { method: "POST", body: formData });
    const data = await res.json();
    logBox.classList.remove("hidden");
    if (!res.ok) {
      logBox.textContent = `Upload failed: ${data.detail || res.statusText}`;
    } else {
      logBox.textContent =
        `Stored photo_id=${data.photo_id} in volume #${data.volume_id} ` +
        `(offset=${data.needle_offset} bytes, size=${formatBytes(data.size_bytes)})\n` +
        `Haystack URL: ${data.url}`;
      input.value = "";
      await Promise.all([loadGallery(), loadVolumes(), refreshStats()]);
      await inspectPhoto(data.photo_id);
    }
  } catch (err) {
    logBox.classList.remove("hidden");
    logBox.textContent = `Upload error: ${err.message}`;
  } finally {
    btn.disabled = false;
    btn.textContent = "Upload to Haystack";
  }
});

document.getElementById("btn-refetch").addEventListener("click", () => {
  if (selectedPhotoId !== null) inspectPhoto(selectedPhotoId);
});

document.getElementById("btn-delete-selected").addEventListener("click", async () => {
  if (selectedPhotoId === null) return;
  const id = selectedPhotoId;
  const res = await fetch(`/api/photos/${id}`, { method: "DELETE" });
  if (!res.ok) {
    const err = await res.json();
    alert(`Delete failed: ${err.detail || res.statusText}`);
    return;
  }
  selectedPhotoId = null;
  document.getElementById("btn-refetch").disabled = true;
  document.getElementById("btn-delete-selected").disabled = true;
  document.getElementById("inspector-body").classList.add("hidden");
  document.getElementById("inspector-empty").classList.remove("hidden");
  await Promise.all([loadGallery(), loadVolumes(), refreshStats()]);
});

async function flushCache(target) {
  await fetch(`/api/caches/flush?target=${target}`, { method: "POST" });
  await refreshStats();
}

document.getElementById("btn-refresh").addEventListener("click", () => {
  refreshStats();
  loadVolumes();
  loadGallery();
});
document.getElementById("btn-flush-dir").addEventListener("click", () => flushCache("directory"));
document.getElementById("btn-flush-photo").addEventListener("click", () => flushCache("photo"));
document.getElementById("btn-flush-all").addEventListener("click", () => flushCache("all"));

// Initial load
refreshStats();
loadVolumes();
loadGallery();
