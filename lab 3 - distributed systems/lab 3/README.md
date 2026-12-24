# Lab 3: Haystack File System (Go + Docker Compose)

A containerized photo object storage system inspired by Facebook's **Haystack** paper (*Beaver et al., OSDI 2010 - "Finding a Needle in Haystack"*), implemented in **Go** with **NGINX**, **MongoDB**, **Redis**, and **Docker Compose**.

The system runs as **6 isolated services** communicating over a Docker bridge network (`haystack-net`), separating the **Control Plane / Directory Tier** (NGINX Reverse Proxy, Go Directory Service, MongoDB, Directory Redis Cache) from the **Data Plane / Photo Store Tier** (Go Append-Only Photo Store Service, Photo Redis Cache, and local `.haystack` volume files).

---

## 1. Architecture Overview

```text
                        Browser / Client
                               |
                               v
   +---------------------------+----------------------------------------+
   |  DIRECTORY & FRONT-END TIER (Docker Compose: haystack-net)         |
   |                                                                    |
   |   [ NGINX Reverse Proxy (:8080) ]                                  |
   |      |                         |                                   |
   |      | /api/* (Control Plane)  | /store/* (Data Plane, direct!)    |
   |      v                         +--------------------------------+  |
   |   [ Go Directory Service (:8000) ]                              |  |
   |      |             |             \                              |  |
   |      | (1) Cache   | (2) Fallback \ (Upload / Delete / Compact) |  |
   |      v             v               \                            |  |
   |   [ Redis ]    [ MongoDB ]          \                           |  |
   |  Dir Cache    Metadata DB            \                          |  |
   +---------------------------------------|-------------------------|--+
                                           | Docker Network (:9000)  |
                                           v                         v
   +---------------------------------------+-------------------------+--+
   |  PHOTO OBJECT STORE & PHOTO CACHE TIER                             |
   |                                                                    |
   |   [ Go Haystack Store Service (:9000) ]                            |
   |      |                                     |                       |
   |      | (1) Check Photo Cache               | (2) Cache MISS:       |
   |      v                                     v     O(1) pread()      |
   |   [ Redis ]                     [ Append-Only `.haystack` Volumes ]|
   |  Photo Cache                    vol_1.haystack, vol_2.haystack     |
   |  (LRU, binary)                  + In-Memory Needle Index (RAM)     |
   +--------------------------------------------------------------------+
```

### How Requests Flow (True Haystack Design)

1. **Upload (`POST /api/photos`)**:
   - Browser sends the photo through **NGINX** to the **Go Directory Service**.
   - Directory picks a write-enabled logical volume (round-robin across volumes `1` and `2`), atomically allocates a unique 64-bit `photo_id` (via MongoDB counter), and generates a cryptographically random `cookie` (prevents unauthorized URL guessing).
   - Directory streams the binary photo over HTTP to the **Go Store Service**, which appends a binary **Needle** to `vol_<id>.haystack`, calls `fsync()`, and updates its in-memory needle index.
   - After Store confirms durability, Directory saves photo metadata in **MongoDB** and returns the canonical Haystack URL: `/store/{volume_id}/{cookie}/{photo_id}`.

2. **Step 1 : Directory Reference Lookup (`GET /api/photos/{photo_id}`)**:
   - Client asks the Directory Service for the photo reference.
   - Directory checks **Directory Redis Cache** first (`X-Directory-Cache: HIT`). On `MISS`, it queries **MongoDB**, caches the result in Redis, and returns `/store/{volume_id}/{cookie}/{photo_id}`.

3. **Step 2 : Direct Photo Fetch (`GET /store/{volume_id}/{cookie}/{photo_id}`)**:
   - Client requests the Haystack URL. **NGINX proxies `/store/*` directly to the Store Service** (completely bypassing the Directory Service and MongoDB).
   - Store Service checks **Photo Redis Cache** first (`X-Photo-Cache: HIT`).
   - On `MISS`, Store looks up `photo_id` in its **in-memory needle index** (`O(1)` hash map lookup), validates the `cookie`, performs **one positional disk read** (`os.File.ReadAt` / `pread`), verifies header/footer magic numbers and IEEE **CRC32 checksum**, populates **Photo Redis Cache**, and returns the image with diagnostic headers (`X-Photo-Cache`, `X-Store-Node`, `X-Needle-Offset`, `X-Volume-Id`, `X-Lookup-Time-Ms`).

4. **Soft-Delete & Volume Compaction**:
   - `DELETE /api/photos/{photo_id}` marks the needle's `flags` byte as `DELETED (0x01)` directly on disk in `vol_<id>.haystack`, removes it from the Store's RAM index, evicts it from **Photo Redis Cache**, marks it deleted in **MongoDB**, and evicts it from **Directory Redis Cache**.
   - `POST /api/volumes/{volume_id}/compact` rewrites only active needles sequentially into a fresh file (`vol_<id>.haystack.compact`), `fsync`s, and atomically swaps it (`os.Rename`) to reclaim wasted disk space without losing surviving photos.

---

## 2. Binary Haystack Needle Format

Instead of storing millions of individual image files (which forces POSIX filesystems to execute multiple disk reads per photo for directory & inode metadata), the Store Service packs photos into large append-only `.haystack` volume files using an 8-byte aligned big-endian binary record:

| Offset | Field | Size | Description |
| :--- | :--- | :--- | :--- |
| `0` | `header_magic` | 4 B | `0xCAFEBABE` framing sentinel |
| `4` | `cookie` | 8 B | Random 64-bit unsigned integer (anti-URL guessing) |
| `12` | `key` | 8 B | Unique 64-bit `photo_id` |
| `20` | `flags` | 1 B | `0x00` = Active, `0x01` = Deleted (updated in place on soft-delete) |
| `21` | `data_size` | 4 B | Length of raw photo payload in bytes |
| `25` | `content_type_len` | 1 B | Length of UTF-8 MIME type string (`0..255`) |
| `26` | `content_type` | var | UTF-8 MIME type (e.g., `image/jpeg`, `image/png`) |
| `26 + ct_len` | `data` | `data_size` | Raw binary image bytes |
| `...` | `footer_magic` | 4 B | `0xDEADBEEF` framing sentinel |
| `...` | `checksum` | 4 B | IEEE CRC32 over `(cookie, key, data_size, ct_len, content_type, data)` |
| `...` | `padding` | `0..7 B` | Zero bytes aligning the needle to an 8-byte boundary |

On restart, the Store Service scans each `vol_<id>.haystack` file sequentially to reconstruct its in-memory index (`photo_id -> offset, total_size, cookie`) while skipping soft-deleted needles.

---

## 3. Project Structure

```text
.
├── README.md
├── Haystack Lab3 Report.docx        
├── go.mod / go.sum                  # Go module definition
├── docker-compose.yml               # Full 6-container Haystack stack
├── cmd/
│   ├── directory/
│   │   ├── main.go                  # Go Directory Service entrypoint
│   │   └── Dockerfile               # Multi-stage Go build -> minimal Alpine image
│   └── store/
│       ├── main.go                  # Go Haystack Store Service entrypoint
│       └── Dockerfile               # Multi-stage Go build -> minimal Alpine image
├── internal/
│   ├── haystack/
│   │   ├── needle.go                # Binary Needle serializer/deserializer + CRC32
│   │   ├── volume.go                # Append-only Volume manager, O(1) ReadAt, recovery, compaction
│   │   └── volume_test.go           # Unit tests for needle integrity, crash recovery, compaction
│   ├── directory/
│   │   ├── config.go                # Directory environment configuration
│   │   ├── cache.go                 # Redis Directory Cache client & telemetry
│   │   ├── db.go                    # MongoDB Directory metadata & volume store
│   │   └── server.go                # Go net/http Directory & request-handling server
│   └── store/
│       ├── config.go                # Store environment configuration
│       ├── cache.go                 # Redis Photo Cache client (raw binary framing, no Base64 bloat)
│       └── server.go                # Go net/http Haystack Store server
├── nginx/
│   ├── nginx.conf.template          # Reverse proxy routing (/api/ -> Directory, /store/ -> Store)
│   └── static/
│       ├── index.html               # Interactive Haystack Web UI & Inspector
│       ├── style.css
│       └── app.js
└── tests/
    └── integration_test.go          # Go end-to-end integration test suite
```

---

## 4. Running & Testing (Go + Docker Compose)

### Prerequisites
- **Go 1.23+** (for running unit & integration tests locally)
- **Docker** and **Docker Compose v2** (`docker compose version`)

### Step 1: Run Go Unit Tests (Binary Needle & Volume Engine)
```bash
go test -v ./internal/...
```
This verifies 8-byte binary needle framing, CRC32 corruption detection, O(1) reads, cookie validation, soft-deletion, volume crash recovery, and compaction.

### Step 2: Build and Start All 6 Containers via Docker Compose
```bash
docker compose up --build -d
```
Verify all 6 containers are running:
```bash
docker compose ps
```
Expected containers:
- `haystack-nginx` (port `8080`)
- `haystack-directory` (Go Directory Service)
- `haystack-mongodb` (Metadata DB)
- `haystack-directory-cache` (Redis Metadata Cache)
- `haystack-store` (Go Photo Store Service, port `9000`)
- `haystack-photo-cache` (Redis Photo Cache)

### Step 3: Run End-to-End Integration Tests
With the stack running, execute the Go integration test suite against NGINX (`http://localhost:8080`):
```bash
go test -v -count=1 -tags=integration ./tests/...
```
This verifies:
- NGINX front-end serving & proxy headers (`X-Proxy-By: NGINX-Haystack-FrontEnd`)
- Cluster health across MongoDB, both Redis caches, and both Go services
- Photo uploads distributed round-robin across volumes `1` and `2`
- Directory lookup `X-Directory-Cache: MISS` → `HIT`
- Direct Store fetch `X-Photo-Cache: MISS` (disk seek with `X-Needle-Offset`) → `HIT` (Redis RAM)
- `403 Forbidden` rejection when the URL cookie is tampered with
- Soft-delete evicting both Redis caches and returning `404` on both Directory and Store
- Volume compaction reclaiming deleted needle bytes while preserving surviving photos on disk

### Step 4: Explore via Web UI or `curl`
Open **`http://localhost:8080`** in your browser to upload photos, inspect the two-step Haystack read trace (`X-Directory-Cache` and `X-Photo-Cache`), flush caches, delete photos, and compact volumes.

Or test via `curl` (replace `sample.jpg` with any image file in the folder):
```bash
# 1. Check health of all components
curl -sS http://localhost:8080/api/health | jq .

# 2. Upload a photo (note the returned photo_id, volume_id, cookie, and url)
curl -sS -F "file=@sample.jpg" http://localhost:8080/api/photos | jq .

# 3. Directory lookup (run twice to see X-Directory-Cache: MISS -> HIT)
curl -i http://localhost:8080/api/photos/100001

# 4. Fetch photo via Haystack URL returned above (run twice to see X-Photo-Cache: MISS -> HIT)
curl -I http://localhost:8080/store/<VOLUME_ID>/<COOKIE>/100001

# 5. Soft-delete photo
curl -sS -X DELETE http://localhost:8080/api/photos/100001 | jq .

# 6. Compact volume to reclaim disk space
curl -sS -X POST http://localhost:8080/api/volumes/<VOLUME_ID>/compact | jq .
```

### Step 5: Live Demonstration Walkthrough
1. **Show Running Services**: Run `docker compose ps` to show all 6 isolated containers (NGINX, Go Directory, MongoDB, Directory Redis, Go Store, Photo Redis).
2. **Upload a Photo**: Upload via `http://localhost:8080` and inspect the `.haystack` volume file inside the store container (`docker exec haystack-store ls -lh /data/volumes`).
3. **Demonstrate Dual-Tier Caching (`MISS` → `HIT`)**:
   - Click **Flush Both Caches**, then click the photo in the gallery to observe `X-Directory-Cache: MISS` and `X-Photo-Cache: MISS` with `X-Needle-Offset`.
   - Click **Re-Fetch Selected Photo** to observe `X-Directory-Cache: HIT` and `X-Photo-Cache: HIT`.
4. **Demonstrate Cookie Protection**: Request the photo URL with a modified cookie digit to show `403 Forbidden`.
5. **Demonstrate Soft-Delete & Volume Compaction**: Delete a photo (observe wasted space / fragmentation in the Volumes table), then click **Compact** to reclaim disk space while surviving photos remain readable.
6. **Demonstrate Crash Recovery**: Run `docker restart haystack-store`  the Store Service scans `vol_*.haystack` on startup, rebuilds its RAM index, and continues serving all stored photos.

### Step 6: Stop & Clean Up
```bash
# Stop containers (preserves MongoDB & .haystack Docker volumes)
docker compose down

# Or stop and remove all stored data for a clean slate
docker compose down -v
```

---

## 5. REST API Reference

### Control Plane  Proxied via NGINX (`http://localhost:8080/api/...`)
| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` | `/api/health` | Health of Directory Service, MongoDB, Directory Redis, and Store Node |
| `POST` | `/api/photos` | Upload photo (`multipart/form-data`, field name `file`) |
| `GET` | `/api/photos?limit=50&skip=0` | List active photos in the directory |
| `GET` | `/api/photos/{photo_id}` | Directory lookup (returns Haystack URL + `X-Directory-Cache` header) |
| `DELETE` | `/api/photos/{photo_id}` | Soft-delete photo on Store + Directory and invalidate both Redis caches |
| `GET` | `/api/volumes` | List logical volumes merged with live physical `.haystack` file stats |
| `POST` | `/api/volumes/{volume_id}/compact` | Trigger volume compaction on the Store Service |
| `GET` | `/api/stats` | Aggregated telemetry across Directory Tier and Store Tier |
| `POST` | `/api/caches/flush?target=all\|directory\|photo` | Flush Redis caches for cold/warm cache testing |

### Data Plane, Proxied Directly to Store (`http://localhost:8080/store/...` or `http://localhost:9000/store/...`)
| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` | `/store/{volume_id}/{cookie}/{photo_id}` | Fetch raw photo bytes (Photo Redis Cache → O(1) `.haystack` disk read) |

### Internal Store Endpoints (`http://localhost:9000/...`)
| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` | `/health` | Store node health, volume stats, and Photo Cache status |
| `POST` | `/internal/volumes/{volume_id}/photos` | Append binary needle to volume (`?photo_id=&cookie=&content_type=`) |
| `DELETE` | `/internal/volumes/{volume_id}/photos/{photo_id}` | Soft-delete needle on disk & evict Photo Cache |
| `POST` | `/internal/volumes/{volume_id}/compact` | Compact volume file and rebuild RAM index |
| `GET` | `/internal/stats` | Live physical volume & Photo Cache metrics |
| `POST` | `/internal/cache/flush` | Flush the Photo Redis Cache |

---

## 6. Environment Variables

| Variable | Default | Service | Description |
| :--- | :--- | :--- | :--- |
| `NGINX_PORT` | `8080` | `nginx` | Host port mapped to NGINX Reverse Proxy |
| `STORE_PORT` | `9000` | `store-service` | Host port mapped to Go Photo Store Service |
| `DIRECTORY_NODE_NAME` | `directory-node` | `directory-service` | Display label for Directory tier |
| `STORE_NODE_NAME` | `store-node-1` | `directory-service`, `store-service` | Display label for Store tier |
| `DEFAULT_VOLUME_IDS` | `1,2` | `directory-service`, `store-service` | Comma-separated logical/physical volume IDs to initialize |
| `DIRECTORY_CACHE_TTL` | `3600` | `directory-service` | TTL in seconds for Directory Redis Cache entries |
| `PHOTO_CACHE_TTL` | `3600` | `store-service` | TTL in seconds for Photo Redis Cache entries |
| `MAX_UPLOAD_BYTES` | `20971520` (20 MB) | `directory-service` | Maximum accepted photo upload size |

---

## 7. Troubleshooting

- **Port `8080` or `9000` already in use**:
  Override the ports when starting Compose:
  ```bash
  NGINX_PORT=8081 STORE_PORT=9001 docker compose up -d
  ```
- **Inspecting container logs**:
  ```bash
  docker logs -f haystack-directory
  docker logs -f haystack-store
  docker logs -f haystack-nginx
  ```
- **Resetting all data (MongoDB + `.haystack` volumes)**:
  ```bash
  docker compose down -v && docker compose up --build -d
  ```
