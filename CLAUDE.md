# CLAUDE.md

ระบบลงทะเบียนชุมนุมโรงเรียน (นักเรียน ~2,500 คน, รอบละ ~450 concurrent) แผนเต็ม สถาปัตยกรรม data model และ roadmap อยู่ใน [README.md](README.md) อ่านก่อนเริ่มงานทุกครั้ง รายละเอียดเฉพาะเรื่องอยู่ใน `docs/` อ่านเมื่องานแตะเรื่องนั้น: [excel.md](docs/excel.md) (import/export Excel และ PDF), [security.md](docs/security.md), [operations.md](docs/operations.md) (image, compose production, backup/restore, env, คิวในวันลงทะเบียน, dependency audit), [go-migration.md](docs/go-migration.md) (แผนร่างย้าย api เป็น Go ทำก่อน O4/O5 ระหว่างย้าย Tech Stack ด้านล่างยังเป็นของระบบ Node จนถึง cutover) ไฟล์นี้เก็บเฉพาะกติกาการทำงานที่ต้องไม่หลุด

**สถานะ:** Phase 4 เสร็จแล้ว งานโค้ดครบ เหลือเฉพาะ O4 runbook EC2 + DNS → O5 + Q6 load test ที่รอเครื่อง EC2: ตัดหน้า "ประวัติของฉัน" (admin ดูที่ `/admin/events` ได้อยู่แล้ว) และ teacher login ออก P3 ข้อความแจ้งนักเรียนเมื่อ admin จัดให้/ย้าย/นำออกจากชุมนุมหรือรายชื่อรอเสร็จ (`adminChange` ในคำตอบของนักเรียนทุกตัว จาก event ล่าสุดในรอบ ไม่มีตัวตนของ admin: `findAdminChange` ใน `apps/api/src/services/student-round.ts`, `adminChangeAfter` ใน `registrations.ts`, `apps/web/src/pages/student/AdminChangeNotice.tsx`) P4 ทบทวน UX แล้ว ชุดแก้เล็ก P4a เสร็จ (นักเรียน login แล้วไป `/student/clubs` ผ่าน `landingPathFor`, ข้อความคิวจบตาม registration, `CardTitle` เป็น `h2` โดยปริยาย (`as="h1"` เฉพาะหน้าที่เป็นการ์ดเดียว), ปุ่มยืนยันที่ทำให้เสียของใช้ variant `destructive` (`destructive` prop ของ `WritePanel`/`ConfirmPanel`), `--input` ≥ 3:1, `Table` เป็น `relative`) และ P4b หน้านักเรียนบนมือถือเสร็จ (ค้นหา/กรอง "ยังรับ" ฝั่ง client ใน `/student/clubs`: `club-filter.ts`, `ClubFilterBar.tsx` ประกาศจำนวนเฉพาะตอนนักเรียนเปลี่ยนตัวกรอง; header บนมือถือสองแถวพร้อมปุ่ม "บัญชี" ใน `AppLayout.tsx`; `useWakeLock` ใน `apps/web/src/lib/wake-lock.ts` ระหว่างถือ ticket ที่ยังใช้ได้ ต้องยืนยันบนมือถือจริงตอน O5; ปุ่มทุกตัว `min-h-11` บนจอแคบ) และ P4c หน้า admin กับ accessibility เสร็จ (แผงที่เปิดใต้ตารางเลื่อนมาให้เห็นและ focus หัวข้อ `useRevealPanel`, focus กลับปุ่มที่เปิด `useReturnFocus`, กล่องยืนยันรับ focus/ปิดด้วย Escape `useConfirmationFocus` ใน `apps/web/src/lib/panel-focus.ts`; `ConfirmPanel` ย้ายไป `apps/web/src/components/`; ช่องรหัสผ่านมีปุ่มแสดง/ซ่อน `PasswordInput.tsx`) Phase 3 เสร็จแล้ว ยกเว้น Q6 (load test บน EC2 พร้อม O5): API ของคิว (Q1: `/api/student/queue` join/heartbeat/done/GET, `apps/api/src/services/queue.ts`, `routes/student-queue.ts`, `packages/shared/src/queue.ts`) หน้ารอคิวที่ `/student/clubs` (Q3: `apps/web/src/pages/student/QueueGate.tsx`, `queue-ui.ts`) บังคับ ticket ที่ `/clubs` และการเขียนที่เอาที่นั่ง (Q2: `requireAdmittedTicket`, `403 queue_required` หน้าผลของฉันส่ง heartbeat ให้ เทสต์ API ที่ลง/เปลี่ยน/อ่าน `/clubs` ต้องเข้าคิวก่อนด้วย `takeTurn`/`admitStudents` ใน `apps/api/test/support/queue.ts`) หน้า admin ของคิวและรอบที่ไม่มีคิว `max_active` = NULL (Q4: join/heartbeat ตอบ `409 queue_off`) และ E2E ของการแก้คิวโดย admin กับเอกสารวันลงทะเบียน (Q5: `e2e/tests/queue-admin.spec.ts` รอบ ม.6 ของตัวเอง, [operations.md](docs/operations.md#คิวในวันลงทะเบียน)) ต่อไป O4 runbook EC2 + DNS แล้ว O5 + Q6 load test บนเครื่องจริง Phase 2 เสร็จแล้ว: API เปลี่ยนชุมนุมแบบ atomic (`changeRegistration`) API waitlist ของนักเรียน (เข้า/ออก + promote engine หลังยกเลิก เปลี่ยนชุมนุม admin แก้จำนวนรับ และยืนยัน import, `apps/api/src/services/waitlist.ts`, `waitlist-promote.ts`) API admin ดูรายชื่อ/เพิ่ม/ย้าย/ลบนักเรียนแทน (PR 3a, `apps/api/src/services/club-members.ts`) และ API admin ดู/ลบรายชื่อรอ กับ event log (PR 3b, `club-waitlist.ts`, `event-log.ts`) หน้าเว็บนักเรียนย้ายชุมนุม/เข้า-ออกรายชื่อรอ/แจ้งได้ที่จาก polling (PR 4, `apps/web/src/pages/student/`) หน้าเว็บ admin ดูรายชื่อสมาชิก/รายชื่อรอ เพิ่ม/ย้าย/นำออกแทนจากปุ่ม "รายชื่อ" ใน `/admin/clubs` (PR 5a, `apps/web/src/pages/admin-clubs/ClubMembersPanel.tsx`, `club-members-ui.ts`) และหน้าเว็บ admin ดูประวัติการลงทะเบียน `/admin/events` พร้อม filter `loginId` ใน API (PR 5b, `apps/web/src/pages/admin-events/`; ตัวกรองอยู่ใน state ไม่ใส่ใน URL เพราะรหัสนักเรียนจะเข้าประวัติเบราว์เซอร์) และเรื่องที่ค้างจาก PR 4 (PR 5c: ข้อความ "เข้ารายชื่อรอ… ลำดับที่" ซ่อนเมื่อข้อมูลล่าสุดไม่มี entry นั้นแล้ว (`isNoticeOutdated`) และเมื่อ poll ทำให้ปุ่มออกจากรายชื่อรอหรือข้อความนั้นที่มี focus หายไป focus ไปที่ข้อความได้ที่หรือ h1 ด้วย `useFocusRescue` ใน `apps/web/src/pages/student/focus-rescue.ts`) เสร็จ งานหน้าเว็บของ Phase 2 ครบแล้ว Phase 1 ข้อ 1–7 และ 9 เสร็จแล้ว (admin: รอบ, import, รหัสผ่านเริ่มต้น, ชุมนุม, export Excel/PDF; นักเรียน: ดูชุมนุม, ลง/ยกเลิก พร้อม concurrency test) เหลือข้อ 8 Ops: O1 image, O2 compose production, O3 backup/restore เสร็จแล้ว เหลือ O4 runbook EC2 + DNS → O5 load test (พร้อม Q6) ซึ่งเลื่อนไว้จนกว่าจะมีเครื่อง EC2 (ระหว่างนี้ทำบน local ตาม README หัวข้อขั้นตอนถัดไป) รายละเอียดและไฟล์ของแต่ละงานดู README หัวข้อ [Roadmap](README.md#roadmap) และเรื่องที่ค้างดู [รายการที่ยังเปิดอยู่](README.md#รายการที่ยังเปิดอยู่)

## กฎที่ห้ามละเมิด

1. **Invariant ต้อง enforce ที่ DB** (UNIQUE, CHECK, `UPDATE ... WHERE registered < capacity`) ห้ามพึ่งการเช็คใน app อย่างเดียว
2. **ใช้ SQL ตรงๆ ผ่าน `pg`** ไม่เพิ่ม ORM, Redis หรือ dependency ใหญ่ โดยไม่ถามก่อน (เหตุผลอยู่ใน README หัวข้อ Tech Stack)
3. **ทุก write transaction ในรอบเริ่มด้วย `pg_advisory_xact_lock(round_id)`** (ลง/ยกเลิก/เปลี่ยนชุมนุม เข้า/ออก waitlist admin แก้ชุมนุม และ admin เพิ่ม/ย้าย/ลบนักเรียนแทน ใช้ `lockRound`/`lockRoundOfClub` ใน `apps/api/src/services/round-lock.ts` admin แก้รอบถือ import lock (`lockImport`) ก่อนแล้วจึง `lockRound` เพราะเขียนแถว `rounds` ที่ import ถือ `FOR SHARE` ส่วนยืนยัน import ใช้ `lockRoundsForImport` ล็อกทุกรอบของภาคเรียนและรอบที่ยังไม่ปิดของภาคเรียนอื่น เรียง id จากน้อยไปมากต่อจาก import lock) ก่อนอ่านอะไรที่ใช้ตัดสินผล `promoteWaitlist` ไม่ล็อกเอง ต้องเรียกใน transaction ที่ถือ lock ของรอบนั้นอยู่แล้ว (import เรียกทีละรอบที่ล็อกไว้ เรียง id และการแก้รอบเรียกทุกครั้งเพราะอาจเปิดรอบ) มีแค่ import ที่ถือหลาย round lock และต้องได้ครบก่อนแตะแถวใด ถ้าเพิ่ม writer ที่ถือหลายรอบต้องล็อกเรียง id แบบเดียวกัน การออกรหัสผ่านเริ่มต้นและการรีเซ็ตรหัสผ่านรายคน (`password-reset.ts`) ถือ import lock (`lockImport`) ก่อน row lock เพื่อไม่ให้ชนกับ import การเขียนของคิว (join/heartbeat/done) ถือ `lockQueue` (`pg_advisory_xact_lock(2, round_id)`) ตัวเดียว ไม่ถือ lock อื่นและเขียนแค่ `queue_tickets` ถ้า writer ใดต้องถือทั้ง round lock และ queue lock ให้ถือ queue lock ทีหลังสุด (เหตุผลเรื่อง deadlock และลำดับ lock ทั้งหมดอยู่ใน `round-lock.ts`)
4. **ห้าม mock Postgres ในเทสต์** ใช้ Testcontainers เสมอ การเปลี่ยนแปลงที่แตะ logic ลง/ยกเลิก/เปลี่ยน/waitlist ต้องมี concurrency test และ invariant check คู่กัน
5. **ไม่เชื่อ role หรือ `student_id` จาก client** ใช้ค่าจาก JWT เท่านั้น
6. **`apps/web` กับ `apps/api` ห้าม import กัน** คุยผ่าน HTTP และ `packages/shared` เท่านั้น
7. **ทุก endpoint เขียนต้อง idempotent** endpoint ที่แตะที่นั่งของนักเรียน (ลง/ยกเลิก และ Phase 2 เปลี่ยน/waitlist/admin แก้แทน) รับ `idempotency_key` และเขียน `registration_events` ส่วน admin endpoint ที่ส่งซ้ำแล้วได้ผลเดิมอยู่แล้ว (สร้าง/แก้/ลบรอบ, แก้ชุมนุม) ไม่รับ key แต่ต้องบันทึกว่า admin คนไหนทำอะไรด้วย `logAdminChange` (`apps/api/src/http/audit-log.ts`) หลัง commit
8. **Export Excel ต้อง escape** ค่าที่ขึ้นต้นด้วย `=`, `+`, `-`, `@` (ใช้ `escapeCellText` ใน `apps/api/src/export/escape-cell.ts` ที่เดียว) และ export รายห้องต้องมีนักเรียนทุกคนในห้อง รวมคนที่ยังไม่ลง (สเปกเต็มดู [docs/excel.md](docs/excel.md#export-รายชื่อ))
9. **ห้ามใส่ข้อมูลจริงใน repo**: ไฟล์ .xlsx ของนักเรียน, `.env*`, `*.dump`, รหัสผ่าน, secret ข้อมูลทดสอบใช้ข้อมูลสมมติเท่านั้น (`templates/` เก็บได้เฉพาะไฟล์เปล่า)
   ไฟล์จริงของโรงเรียนเก็บนอก repo (เช่น `~/club-registration-data/`) ไฟล์ตัวอย่างสร้างด้วย `generate-sample-import` ลง `samples/` (gitignored) ไม่ commit และ CI ตรวจด้วย `scripts/check-no-data-files.sh`
10. **ห้ามใส่ secret/PII ใน log**
11. **ห้าม `dangerouslySetInnerHTML`** กับข้อความที่ admin กรอก
12. **repo นี้เป็น Public** ห้าม commit อะไรที่ระบุตัวโรงเรียน นักเรียน หรือครูจริง รวมถึง domain, IP, ชื่อ bucket และข้อมูลทดสอบที่ลอกจากของจริง ตัวอย่างและ seed data ใช้ข้อมูลสมมติเท่านั้น ถ้าไม่แน่ใจว่าไฟล์ปลอดภัยพอจะ commit ไหม ให้ถามก่อน

## Tech Stack

ล็อกแล้ว ห้ามเปลี่ยนหรือเพิ่มของใหญ่โดยไม่ถามก่อน เหตุผลของแต่ละตัวดู README ตอน scaffold ให้ pin เวอร์ชันใน `package.json` และ `engines.node`

| ชั้น | ใช้ | หมายเหตุ |
|---|---|---|
| Runtime | Node.js 24 LTS (≥ 24.7) | ใช้ ESM ล้วน (`"type": "module"`) ต้อง ≥ 24.7 เพราะใช้ `crypto.argon2` |
| ภาษา | TypeScript (`strict: true`) | target ES2023, module `NodeNext` (`apps/web` ใช้ `Bundler`) pin 6.0.x เพราะ `typescript-eslint` ยังไม่รองรับ 7 |
| Package manager | pnpm workspaces | monorepo เดียว: `apps/api`, `apps/web`, `packages/shared` |
| Backend | Fastify + `fastify-type-provider-zod` | validation และ type มาจาก Zod schema เดียว |
| Validation | Zod | นิยามไว้ใน `packages/shared` ที่เดียว |
| Database | PostgreSQL + `pg` | SQL ตรงๆ ใช้ parameterized query (`$1, $2`) เสมอ ห้ามต่อ string |
| Migration | `node-pg-migrate` | migration เป็น SQL ไฟล์ แยกจาก app |
| Auth | `@fastify/jwt` (HS256) + `@fastify/cookie`, argon2id จาก `node:crypto` | session cookie + `session_version` ดู [docs/security.md](docs/security.md) |
| Router (FE) | `react-router` (SPA mode) | route ทั้งหมดอยู่ที่ `apps/web/src/routes.tsx` หน้าเมนูโหลดแยก chunk ด้วย `React.lazy` (ไม่ใช้ route `lazy` เพราะจะโหลดก่อน `RequireSession` ตรวจ role) |
| Frontend | Vite + React + Tailwind + shadcn/ui | SPA ไม่ใช้ SSR ธีมพื้นขาว (light อย่างเดียว) สีเป็น token ใน `apps/web/src/index.css` ใช้ token ไม่ hardcode สี ฟอนต์ Anuphan self-host (`@fontsource-variable/anuphan`) ห้ามโหลดฟอนต์จาก CDN (CSP `font-src 'self'`) |
| Data fetching | TanStack Query | polling คิว/สถานะ |
| Excel | `exceljs` | import/export .xlsx |
| PDF | `pdfkit` + ฟอนต์ Sarabun (SIL OFL 1.1) | export รายชื่อ ฟอนต์อยู่ที่ `apps/api/assets/fonts/` (มี `OFL.txt` คู่กัน) และต้องไปกับ `dist/` ตอน deploy ห้ามเปลี่ยนฟอนต์โดยไม่ลองชื่อที่มีสระบน/ล่างและวรรณยุกต์ก่อน ([docs/excel.md](docs/excel.md#export-รายชื่อ)) |
| Test | Vitest + Testcontainers, Playwright (E2E) | Postgres จริง ไม่ mock E2E อยู่ใน `e2e/` แยกจาก `apps/web` เพราะ setup ใช้โค้ดของ api |
| Deploy | Docker image 2 ตัว (`api` = Node, `web` = Caddy + ไฟล์ build ของ React) + Docker Compose | เครื่องเดียวบน EC2 (t4g = arm64) build บนเครื่องเอง ไม่มี registry Caddy เสิร์ฟหน้าเว็บ + SPA fallback และ proxy `/api/*` ไม่ใช้ `@fastify/static` base image pin ทั้ง tag และ digest ใน `Dockerfile` |

**ไม่ใช้:** Next.js, Redis, ORM (Prisma/Drizzle), serverless, แยก repo FE/BE

**เครื่องมือคุณภาพโค้ด:** ESLint (flat config) + Prettier, `tsc --noEmit` เป็น typecheck, `apps/web` เพิ่ม `eslint-plugin-react-hooks` และ `eslint-plugin-jsx-a11y`

## Commands

ตั้งค่าครั้งแรก (ต้องมี Docker และ Node 24 ≥ 24.7 ส่วน pnpm มาจาก Corepack) ถ้าใช้ Node เวอร์ชันอื่น `pnpm install` จะไม่ยอมติดตั้ง เพราะเปิด `engineStrict` ใน `pnpm-workspace.yaml`

```bash
corepack enable
pnpm install
cp .env.example .env
echo "JWT_SECRET=$(openssl rand -base64 48)" >> .env
docker compose up -d --wait   # หรือเปิด Postgres ของตัวเองที่ DATABASE_URL ชี้อยู่
```

ใช้งานประจำ

```bash
pnpm dev                # migrate → seed บัญชี demo → api (:3000) + web (:5173) ใน terminal เดียว
pnpm --filter api seed-dev --reset   # สุ่มรหัสบัญชี demo ใหม่ (ลืมรหัส/ไฟล์หาย)
pnpm --filter api create-admin <login_id>   # admin จริง แสดงรหัสครั้งเดียว บังคับเปลี่ยนตอน login แรก
pnpm --filter api generate-template   # สร้าง templates/import-template.xlsx ใหม่หลังแก้คอลัมน์ใน packages/shared
pnpm --filter api generate-sample-import   # ไฟล์ import สมมติ 3 ไฟล์ลง samples/ (gitignored ห้าม commit) รวมนักเรียน demo ตรงกับ seed-dev
scripts/lint-shell.sh   # shellcheck ทุก shell script ที่ git track (pnpm lint:sh ต้องมี shellcheck ในเครื่อง CI ใช้ของ Ubuntu 24.04)
scripts/check-no-data-files.sh   # ล้มถ้า git track .xlsx/.xls/.csv/.dump/.sql.gz/.tar.gz นอก templates/ หรือ env file ที่ไม่ใช่ *.example (ขั้นแรกของ CI)
pnpm typecheck
pnpm lint
pnpm format
pnpm test               # Vitest + Testcontainers (ต้องเปิด Docker)
pnpm test:coverage      # เหมือน pnpm test + coverage (v8) ล้มถ้าต่ำกว่า thresholds ใน vitest config ของแต่ละ package (CI ใช้ตัวนี้) รายงาน HTML ที่ <package>/coverage/ (gitignored)
pnpm audit:deps         # ล้มถ้า lockfile มี advisory ระดับ high/critical ที่ไม่ได้ ignore (ไม่ต้อง install)
pnpm e2e                # Playwright (e2e/): Chromium กับ web + api + Postgres (Testcontainers) ด้วยข้อมูลสมมติ ต้องเปิด Docker และมี Chromium ของ Playwright
pnpm build
scripts/smoke-images.sh   # build image api + web (+ api-go) แล้วรันกับ Postgres จริง ตรวจ health/headers/non-root/shutdown (ต้องเปิด Docker)
scripts/smoke-compose.sh  # รัน compose.prod.yml ทั้ง stack ผ่าน HTTPS (CA ภายในของ Caddy) พอร์ต 18080/18443 แล้วลบทิ้ง
scripts/smoke-backup.sh   # backup/restore จริงกับ stack (:80, พอร์ต 18081/18444) + MinIO เป็น S3 ด้วยข้อมูลสมมติ แล้วลบทิ้ง
```

Go api ระหว่างย้าย (`apps/api-go`, [docs/go-migration.md](docs/go-migration.md)) ต้องมี Go ตาม `toolchain` ใน `go.mod` คำสั่ง root ข้างบน (`typecheck`, `lint`, `test`, `test:coverage`, `build`) รวม Go แล้วผ่าน `apps/api-go/package.json` เครื่องมือ pin เวอร์ชันใน `package.json` นั้นและรันด้วย `go run <module>@<version>`

```bash
pnpm --filter api-go test     # go test -race ./... (Testcontainers ต้องเปิด Docker เทสต์ interop รัน migrate และ server ของ Node ด้วย Node 24)
pnpm --filter api-go lint     # go mod tidy -diff + golangci-lint (.golangci.yml)
pnpm audit:go                 # govulncheck
(cd apps/api-go && go generate ./migrations)   # copy migration ใหม่จาก apps/api/migrations (เทสต์ล้มถ้าสองที่ไม่ตรงกัน)
(cd apps/api-go && go run ./cmd/club-api serve)   # หรือ migrate / healthcheck / create-admin <login_id>: env ชุดเดียวกับ Node แต่ APP_ENV แทน NODE_ENV และไม่อ่าน .env เอง
(cd apps/api-go && go run ./cmd/club-dev seed-dev [--reset])   # บัญชี demo ชุดเดียวกับ Node (DATABASE_URL ของเจ้าของ) เขียน .dev-credentials.txt ที่ root ไฟล์เดียวกัน ไม่ยอมรันเมื่อ APP_ENV=production และไม่อยู่ใน image
```

Production (บนเครื่องจริง รายละเอียดดู [docs/operations.md](docs/operations.md#compose-ของ-production-o2)) ใช้ `compose.prod.yml` คู่กับ env file เสมอ ทุก service ใช้ `<<: *hardening` (`cap_drop: [ALL]`, `no-new-privileges`, `read_only` + tmpfs เท่าที่ต้องเขียน postgres รันเป็น uid 70) service ใหม่ต้องใส่ด้วย ไฟล์จริง `deploy/production.env` (gitignored ด้วย `*.env`) ทำจาก `deploy/production.env.example` ห้าม commit ค่าจริง และ `docker-compose.yml` ยังเป็น Postgres ของ dev อย่างเดียว

```bash
alias dcp='docker compose -f compose.prod.yml --env-file deploy/production.env'
dcp build && dcp up -d --wait   # postgres → migrate (รันทุก up แล้วจบ) → api → web
dcp run --rm --no-deps api node dist/create-admin.js <login_id>   # --no-deps ไม่ให้ migrate รันซ้ำ
dcp logs -f api
git pull && dcp build && dcp up -d --wait   # อัปเดต ห้าม down -v (ลบ DB และใบรับรอง)
scripts/backup.sh [--include-certs] [--local-only]   # pg_dump → ตรวจ → S3 (SSE) ค่าจาก BACKUP_* ใน env file
scripts/restore.sh --target-db drill_check latest   # ซ้อมกู้ลง DB ชั่วคราว ไม่แตะ production
scripts/restore.sh --yes latest|latest-local|<s3-uri|ไฟล์>   # กู้ production (ไม่มี --yes = ปฏิเสธ)
```

backup/restore ([docs/operations.md](docs/operations.md#backup-และ-restore-o3)): dump มี PII ทั้งหมด ไฟล์ 600 ในไดเรกทอรี 700 ห้ามพิมพ์เนื้อหาหรือแถวออก log ห้ามใส่ชื่อ bucket/account id/region จริงใน repo restore กู้ลง DB ใหม่แล้วสลับชื่อใน transaction เดียว (ห้ามเปลี่ยนเป็น `--clean` ลง DB เดิม เพราะได้ข้อมูลผสมเมื่อ schema ต่างกัน) ตรวจ dump ด้วยการอ่านทั้งไฟล์ (`--list` อย่างเดียวไม่จับไฟล์ที่ถูกตัด) แก้ script แล้วต้องรัน `scripts/smoke-backup.sh` และ `scripts/lint-shell.sh`

บัญชี demo (`demo-admin`, `demo1001`, `demo1002`, `demo2001`) เป็นข้อมูลสมมติ ไม่บังคับเปลี่ยนรหัส รหัสสุ่มตอนสร้างครั้งแรกแล้วเก็บใน `.dev-credentials.txt` (gitignored, 600) รัน `pnpm dev` ซ้ำไม่เปลี่ยนรหัส `seed-dev` ไม่ยอมรันเมื่อ `NODE_ENV=production` ส่วน production สร้าง admin ด้วย `node dist/create-admin.js <login_id>` หลัง `pnpm build` หรือใน image `docker run --rm -it -e DATABASE_URL club-registration-api node dist/create-admin.js <login_id>` ด้วย `DATABASE_URL` ของ `club_app` (migration ก็เช่นกัน: `node dist/migrate.js` ด้วย `DATABASE_URL` ของเจ้าของ DB และ `APP_DB_PASSWORD`) image `api` ไม่มี `seed-dev`/`generate-template`/`dist/dev/` (รวม `generate-sample-import`, ลบตอน build)

`packages/shared` ไม่ต้อง build ตอน dev และ test เพราะ export condition `@club-registration/source` ชี้ไปที่ `src/` (Vitest ของ api ใช้ alias แทน) ส่วน production ใช้ `dist/` จาก `pnpm build`

## การทำงาน

- ทำทีละ Phase ตาม README อย่าข้ามไปทำของ Phase หลัง ยกเว้น migration แรกที่สร้างตารางครบทุก phase ไว้ก่อน
- ตัวเลข performance ใน README เป็นการประเมิน ห้ามอ้างเป็นข้อเท็จจริงจนกว่าจะ load test
- ก่อนบอกว่างานเสร็จ ต้องรัน typecheck และ test จริง แล้วรายงานผลตามที่เห็น
- ถ้าต้องตัดสินใจที่ขัดกับ README (เปลี่ยน stack, เปลี่ยนกติกาธุรกิจ) ให้ถามก่อนและอัปเดต README ในงานเดียวกัน

## ภาษาและสไตล์

- คุยและเขียนเอกสารเป็นภาษาไทย ส่วนโค้ด ชื่อตัวแปร ชื่อตาราง และ commit message เป็นภาษาอังกฤษ
- Schema ของ request/response นิยามเป็น Zod ใน `packages/shared` ที่เดียว แก้กฎ validate หรือ normalize แล้วต้องมีเทสต์ใน `packages/shared/test/` (`pnpm --filter @club-registration/shared test` ไม่ต้องใช้ Docker)

### Code style (ES6+ / modern TypeScript)

ใช้กับ `apps/web`, `packages/shared`, `e2e` และ `apps/api` (Node) จนถึง cutover ส่วนโค้ด Go ใช้หัวข้อ [Code style (Go)](#code-style-go-idiomatic-go)

**โมดูล**
- ใช้ ES Modules (`import`/`export`) เท่านั้น ห้าม `require` / `module.exports`
- import ไฟล์ในโปรเจกต์ต้องมีนามสกุล `.js` (ข้อกำหนดของ `NodeNext`) เช่น `import { db } from './db.js'`
- ใช้ `import type { ... }` สำหรับ import ที่เป็น type อย่างเดียว
- ใช้ named export เป็นหลัก ใช้ `export default` เฉพาะที่ framework บังคับ (เช่น component ที่ lazy load)

**ตัวแปรและฟังก์ชัน**
- `const` เป็นค่าเริ่มต้น ใช้ `let` เมื่อต้อง reassign จริง ห้าม `var`
- ใช้ arrow function สำหรับ callback และฟังก์ชันสั้นๆ ฟังก์ชันระดับ module ที่ export ใช้ `const name = (...) => {}` หรือ `function` ก็ได้ แต่ให้สม่ำเสมอทั้งไฟล์
- ใช้ default parameter, destructuring, spread/rest, template literal แทนการต่อ string
- ใช้ optional chaining (`?.`) และ nullish coalescing (`??`) แทน `&&` / `||` ที่ใช้เช็ค null/undefined
- ใช้ `===` / `!==` เสมอ

**Async**
- ใช้ `async`/`await` ห้าม `.then()` chain และห้าม callback style
- ทุก Promise ต้องถูก `await` หรือจัดการ error ชัดเจน (เปิด rule `no-floating-promises`)
- งานที่ไม่พึ่งกันใช้ `Promise.all` ส่วน query ใน transaction เดียวต้องรันต่อกันทีละอัน

**Data และ collection**
- ใช้ `map` / `filter` / `reduce` / `find` / `some` / `every` แทน `for` ที่ไว้แค่แปลงข้อมูล ใช้ `for...of` เมื่อมี `await` หรือต้อง break
- ห้าม mutate argument หรือ state ที่ส่งเข้ามา คืนค่าใหม่แทน
- ใช้ `Map` / `Set` เมื่อต้อง key lookup หรือกันซ้ำ
- ใช้ `Object.freeze` / `as const` กับค่าคงที่และ enum-like value แทน TypeScript `enum`

**TypeScript**
- `strict: true` ห้าม `any` ใช้ `unknown` แล้ว narrow (หรือ parse ด้วย Zod) ห้าม `@ts-ignore` ยกเว้นมีคอมเมนต์อธิบายเหตุผล
- type ของข้อมูลจาก API ให้ `z.infer<typeof schema>` ไม่เขียนซ้ำด้วยมือ
- ใช้ `type` สำหรับ union/ข้อมูล ใช้ `interface` เฉพาะที่ต้อง extend
- ห้าม non-null assertion (`!`) นอกเทสต์

**โครงสร้างโค้ด**
- เน้น function ธรรมดาและ pure function ใช้ `class` เฉพาะเมื่อมี state ที่ต้องสืบทอดจริง
- 1 ฟังก์ชันทำ 1 เรื่อง logic ธุรกิจ (ลง/ยกเลิก/promote) แยกเป็นฟังก์ชันที่รับ DB client เป็น argument เพื่อทดสอบและรันใน transaction เดียวกันได้
- Error ธุรกิจ (`club_full`, `already_registered`) ใช้ error class/code ที่นิยามไว้ที่เดียว แล้วแปลงเป็น HTTP status ที่ชั้น route

**การตั้งชื่อ**
- ตัวแปร/ฟังก์ชัน `camelCase`, type/component `PascalCase`, ค่าคงที่ระดับ module `UPPER_SNAKE_CASE`
- ไฟล์ `kebab-case.ts` (React component ใช้ `PascalCase.tsx`)
- ตาราง/คอลัมน์ใน DB เป็น `snake_case` แปลงเป็น `camelCase` ที่ชั้น data access ที่เดียว

**Format**
- 2 spaces, single quote, semicolon, trailing comma แบบ `all`, ความยาวบรรทัด 100 (ให้ Prettier จัดการ ไม่ถกเรื่อง style ในรีวิว)
- คอมเมนต์เขียนเฉพาะ "ทำไม" ไม่เขียน "ทำอะไร" ที่โค้ดบอกอยู่แล้ว

### Code style (Go: idiomatic Go)

ใช้กับโค้ด Go ทั้งหมด (`apps/api-go/` ระหว่างย้าย ดู [docs/go-migration.md](docs/go-migration.md)) ยึดตาม [Effective Go](https://go.dev/doc/effective_go), [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments) และ [Google Go Style Guide](https://google.github.io/styleguide/go/) ถ้าข้อในหัวข้อนี้ขัดกับสามแหล่งนั้น ให้ทำตามหัวข้อนี้ กฎที่ห้ามละเมิดด้านบนใช้กับ Go ทุกข้อ

**เวอร์ชันและเครื่องมือ**
- pin เวอร์ชัน Go ใน `go.mod` (`go` และ `toolchain`) และ pin base image ใน `Dockerfile` ทั้ง tag และ digest commit `go.sum` เสมอ และ `go mod tidy` ต้องไม่เปลี่ยนไฟล์ (CI ตรวจ)
- format ด้วย `gofmt` และ `goimports` ไม่ถกเรื่อง format ในรีวิว
- `go vet` เป็น typecheck และ `golangci-lint` เป็น lint (config ใน `.golangci.yml`) เปิดอย่างน้อย `errcheck`, `govet`, `staticcheck`, `ineffassign`, `unused`, `errorlint`, `bodyclose`, `rowserrcheck`, `sqlclosecheck`, `noctx`, `gosec`, `revive` ข้าม rule ได้เฉพาะ `//nolint:<rule> // <เหตุผล>` บรรทัดเดียว ห้ามปิดทั้งไฟล์
- `go test -race` ทุกครั้ง (CI ด้วย) และ `govulncheck` ใน audit

**โครงสร้าง package**
- `cmd/club-api/main.go` เป็น entry เดียว มี subcommand (`serve`, `migrate`, `healthcheck`, `create-admin` ฯลฯ) และทำแค่อ่าน config, ประกอบ dependency แล้วเรียก `run(ctx) error` ไม่มี logic ธุรกิจ
- โค้ดอื่นอยู่ใต้ `internal/` แบ่ง package ตามเรื่อง (เช่น `internal/seat`, `internal/queue`, `internal/importer`, `internal/export`, `internal/auth`, `internal/httpapi`) ไม่แบ่งตามชั้น (`models`, `controllers`) และห้ามตั้งชื่อ `util`, `common`, `helpers`, `base` ไม่ใช้ `pkg/`
- import วนกันไม่ได้ (Go บังคับ) ถ้าวนแปลว่าแบ่ง package ผิด ให้ย้าย type ที่ใช้ร่วมลง package ที่เล็กกว่า ไม่ใช่รวมทุกอย่างเป็นก้อนเดียว
- ห้าม global state ที่เปลี่ยนได้ (`var` ระดับ package มีได้แค่ sentinel error และค่าที่ไม่เปลี่ยน) ห้าม `init()` ส่ง dependency ผ่าน struct หรือ argument

**การตั้งชื่อ**
- `MixedCaps` / `mixedCaps` เท่านั้น ไม่ใช้ `snake_case` หรือ `UPPER_SNAKE_CASE` ในโค้ด (ค่าคงที่ก็เป็น `MaxImportSize`)
- ตัวย่อเป็นตัวใหญ่ทั้งคำ: `ID`, `URL`, `HTTP`, `JSON`, `SQL` (`roundID`, `loginID`, `parseURL`)
- ชื่อ package สั้น ตัวเล็ก คำเดียว ไม่มี `_` และชื่อข้างในไม่ซ้ำชื่อ package (`queue.Join` ไม่ใช่ `queue.QueueJoin`)
- getter ไม่ใส่ `Get` (`round.Status()`), receiver ชื่อสั้น 1–2 ตัวอักษรและเหมือนกันทั้ง type, interface ที่มี method เดียวลงท้าย `-er`
- ไฟล์ `snake_case.go` เทสต์ `*_test.go`
- ตาราง/คอลัมน์ใน DB เป็น `snake_case` แปลงเป็น field ของ struct ที่ชั้น data access ที่เดียว json tag เป็น camelCase ตาม contract

**Error**
- `error` เป็นค่าคืนตัวสุดท้ายเสมอ และต้องตรวจทุกตัว ห้ามทิ้งด้วย `_` เว้นแต่มีคอมเมนต์บอกเหตุผล
- ห่อ error ด้วย `fmt.Errorf("load round %d: %w", id, err)` เพื่อบอกว่าล้มที่ไหน ตรวจด้วย `errors.Is` / `errors.As` ห้ามเทียบข้อความ
- ข้อความ error ขึ้นต้นตัวเล็ก ไม่มีจุดท้าย และห้ามมี secret/PII (รหัสผ่าน, token, ชื่อนักเรียน) เพราะไปจบใน log
- จัดการ error ที่เดียว: จะ log หรือคืนกลับ อย่าทำทั้งสองอย่าง
- error ธุรกิจ (`club_full`, `already_registered`) เป็น type เดียวที่มี code จาก `ERROR_CODES` นิยามไว้ที่เดียว แปลงเป็น HTTP status ที่ชั้น handler และไม่ส่งข้อความของ DB หรือ stack ให้ client
- `panic` ใช้เฉพาะกรณีที่เป็น bug ของโปรแกรมจริงๆ ไม่ใช้แทน error ส่วน server มี recover middleware ที่ตอบ `500 internal_error`

**Context และ concurrency**
- ฟังก์ชันที่ทำ I/O รับ `ctx context.Context` เป็น argument แรกเสมอ ใช้ context ของ request ต่อไปจนถึง query ห้ามเก็บ context ใน struct ห้ามใช้ `context.Background()` กลางทาง
- ไม่เปิด goroutine เองใน request handler เว้นแต่จำเป็นจริง ทุก goroutine ต้องรู้ว่าจบเมื่อไหร่และใครรอ (ไม่มี goroutine ลอย) ใช้ `sync.WaitGroup` (`errgroup` อยู่ใน `golang.org/x/sync` ต้องถามก่อนเพิ่มเหมือน dependency อื่น)
- state ที่หลาย goroutine ใช้ร่วมกันต้องมี `sync.Mutex` คุม หรือส่งผ่าน channel การจำกัดงานพร้อมกัน (argon2) ใช้ semaphore เป็น buffered channel
- query ใน transaction เดียวกันรันต่อกันทีละอันเสมอ ห้ามแตก goroutine ใน transaction

**Database (`pgx`)**
- logic ธุรกิจเป็นฟังก์ชันที่รับ interface ของ DB (`Querier` ที่ทั้ง `pgxpool.Pool` และ `pgx.Tx` ใช้ได้) เพื่อทดสอบและรันใน transaction เดียวกันได้
- transaction ผ่าน helper เดียว (`withTx(ctx, pool, func(tx pgx.Tx) error) error`) ที่ `defer tx.Rollback(ctx)` เสมอ (Rollback หลัง Commit ไม่มีผล) จึงคืน connection ทุกทาง
- `rows.Close()` ด้วย `defer` และตรวจ `rows.Err()` หลังวนเสมอ หรือใช้ `pgx.CollectRows`
- SQL ตรง parameterized (`$1, $2`) ระบุคอลัมน์ ห้าม `SELECT *` ห้ามต่อ string เข้า SQL
- advisory lock และลำดับ lock ตามกฎข้อ 3 ทุกตัวอยู่ใน package เดียว (แทน `round-lock.ts`) พร้อมคอมเมนต์เหตุผลเรื่อง deadlock

**HTTP และ JSON**
- handler บาง: decode → validate → เรียก service → encode ไม่มี SQL ใน handler
- decode request ผ่าน helper เดียว: จำกัดขนาด body, `DisallowUnknownFields()`, ปฏิเสธข้อมูลต่อท้าย object และปฏิเสธ key ที่ตัวพิมพ์ไม่ตรง (`encoding/json` จับคู่แบบไม่สนตัวพิมพ์) แล้ว validate ทุก field ต่อทันที ให้ได้ผลเท่ากับ Zod strict schema ใน `packages/shared`
- PATCH ที่ต้องแยก "ไม่ส่ง / ส่ง `null` / ส่งค่า" ใช้ type ของตัวเอง (เช่น `Optional[T]`) ไม่ใช้ pointer ธรรมดา
- response ใช้ struct ที่มี json tag ครบ ห้ามส่ง `map[string]any` และเวลาใช้ type ที่ marshal เป็นรูปแบบเดียวกับ `toISOString()` ของ JS ดู [docs/go-migration.md](docs/go-migration.md#contract-ที่ต้องรักษา)
- `http.Server` ตั้ง `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout` เสมอ และปิดด้วย `Shutdown(ctx)` เมื่อได้ SIGTERM

**Type และการออกแบบ**
- รับ interface คืน struct interface นิยามฝั่งที่ใช้และเล็กที่สุดเท่าที่ใช้จริง ไม่สร้าง interface ล่วงหน้าเผื่อ mock
- ห้าม `any` / `interface{}` เว้นแต่จำเป็นจริง (เช่นส่งต่อให้ library) ใช้ generics เมื่อช่วยลดโค้ดซ้ำจริงเท่านั้น
- enum-like ใช้ typed constant (`type Role string` + `const RoleStudent Role = "student"`) และตรวจค่าที่ไม่รู้จักตอนรับเข้ามา
- ออกแบบให้ zero value ใช้ได้หรือมี constructor `NewX` ที่คืน error ถ้าค่าเริ่มต้นไม่ถูก
- early return ให้ทางปกติอยู่ชิดซ้าย ไม่มี `else` หลัง `return`
- ห้าม `unsafe` และห้ามใช้ `reflect` ใน logic ของ app ใช้ `crypto/rand` สำหรับค่าสุ่มทุกชนิดที่เกี่ยวกับความปลอดภัย และ `crypto/subtle` สำหรับเทียบค่าลับ

**Log**
- `log/slog` แบบ JSON มี request id ทุกบรรทัด ใช้ key-value (`slog.Int("round_id", id)`) ไม่ต่อ string ห้าม log secret/PII ตามกฎข้อ 10

**Testing**
- table-driven test ด้วย `t.Run` ชื่อ subtest บอกพฤติกรรม โครง Arrange–Act–Assert เหมือนเดิม
- helper เรียก `t.Helper()` และคืนทรัพยากรด้วย `t.Cleanup` ไม่พึ่ง `TestMain` ที่แชร์ state ระหว่างเทสต์
- ใช้ Postgres จริงผ่าน `testcontainers-go` ห้าม mock Postgres เทสต์ที่แยก DB/schema ของตัวเองใช้ `t.Parallel()` ได้
- เทียบผลด้วย stdlib (เทียบ field ตรงๆ หรือ `reflect.DeepEqual` ในเทสต์) ไม่เพิ่ม library assertion โดยไม่ถามก่อน
- concurrency test ต้องผ่านเมื่อรันด้วย `-race`

**คอมเมนต์**
- เขียนเฉพาะ "ทำไม" เหมือนฝั่ง TypeScript ไม่บังคับ doc comment ทุก identifier ที่ export เพราะทุกอย่างอยู่ใน `internal/` แต่ถ้าเขียน doc comment ให้ขึ้นต้นด้วยชื่อของสิ่งนั้นตามธรรมเนียมของ Go

## Best practice

> ข้อที่ระบุ (เสนอ) เป็นข้อเสนอเพิ่มจาก README ยืนยันตอน scaffold

### TypeScript / Lint
- `tsconfig`: `strict`, `noUncheckedIndexedAccess`, `exactOptionalPropertyTypes`, `noImplicitOverride`, `verbatimModuleSyntax`, `isolatedModules`
- ESLint เปิดอย่างน้อย: `@typescript-eslint/no-floating-promises`, `no-misused-promises`, `no-explicit-any`, `consistent-type-imports`, `eqeqeq`, `no-restricted-imports` (กัน web↔api import กัน)
- `apps/web`: `react-hooks` recommended (`exhaustive-deps` เป็น error เพราะ warning ไม่ทำให้ `pnpm lint`/CI ล้ม) และ `jsx-a11y` recommended (`<Label>` ถูกตรวจเหมือน `<label>`) ข้าม rule ได้เฉพาะ `eslint-disable-next-line <rule>` บรรทัดเดียวพร้อมเหตุผลในคอมเมนต์ ห้ามปิดทั้งไฟล์
- CI/ก่อน commit ต้องผ่าน `typecheck` + `lint` + `test` ห้าม merge ถ้าแดง CI อยู่ที่ `.github/workflows/ci.yml` (job `check`: `scripts/check-no-data-files.sh`, `scripts/lint-shell.sh`, format:check, typecheck, lint, test:coverage, build และ job `images`: `scripts/smoke-images.sh`, `scripts/smoke-compose.sh` แล้ว `scripts/smoke-backup.sh` และ job `e2e`: `pnpm e2e` ทุกตัวรันในเครื่องด้วยคำสั่งเดียวกันได้) รันทุก PR และทุก push เข้า `main` ส่วน `.github/workflows/audit.yml` รัน `pnpm audit:deps` และ `pnpm audit:go` ทุก PR, push เข้า `main` และทุกวัน action pin ด้วย commit SHA ถ้าเพิ่มขั้นตอนให้รันซ้ำในเครื่องได้ด้วยคำสั่ง `pnpm` เดียวกัน

### Security
- Password hash ด้วย **argon2id** (`crypto.argon2` ของ Node, เก็บเป็น PHC string) ห้าม MD5/SHA ธรรมดา เทียบด้วย `timingSafeEqual`
- JWT: อายุสั้น, ระบุ algorithm ตอน verify, ห้ามใส่ข้อมูลอ่อนไหวใน payload, เก็บฝั่ง client เป็น `HttpOnly; Secure; SameSite` cookie ถ้าทำได้ แทน `localStorage`
- เปิด `@fastify/helmet` และ `@fastify/rate-limit` (`global: false` เลือกเปิดราย route ด้วย `app.createRateLimit()`) body limit 64 KiB (route อัปโหลดตั้งเอง)
- Route ที่ต้อง login ใช้ `guard()` จาก `createAuthGuard` (`apps/api/src/auth/session.ts`) ระบุ `roles` เมื่อจำกัด role
- Route เขียนที่ไม่ได้รับ JSON (เช่น multipart อัปโหลด ซึ่ง form ข้ามเว็บส่งได้โดยไม่มี preflight) ต้องเรียก `assertSameOrigin` (`apps/api/src/http/same-origin.ts`) ใน preHandler
- Validate input ทุกจุดด้วย Zod ที่ขอบระบบ (body, query, params, ไฟล์ที่อัปโหลด) ไม่เชื่อข้อมูลภายนอก
- Error response ไม่เปิดเผย stack trace หรือข้อความจาก DB ให้ client
- Dependency: ใช้ lockfile และ `pnpm install --frozen-lockfile` ใน CI/Docker, Docker รันด้วย non-root user, `pnpm audit:deps` ล้มเมื่อมี advisory ระดับ high/critical การ ignore advisory ทำได้เฉพาะตัวที่ยังไม่มีเวอร์ชันแก้และเข้าไม่ถึง app ใส่ใน `auditConfig.ignoreGhsas` ของ `pnpm-workspace.yaml` พร้อมเหตุผล และลบทันทีที่มีเวอร์ชันแก้ ห้ามลด `--audit-level` เพื่อให้ผ่าน Dependabot (`.github/dependabot.yml`) เปิด PR อัปเดต npm, Go module (`apps/api-go`) และ GitHub Actions ทุกสัปดาห์ ([docs/operations.md](docs/operations.md#dependency-audit))

### Database
- Timestamp ใช้ `timestamptz` เสมอ เก็บเป็น UTC แปลงเวลาไทยที่ชั้นแสดงผล
- Migration เป็น forward-only ห้ามแก้ migration ที่ commit/deploy แล้ว ให้เพิ่มไฟล์ใหม่
- api ต่อ DB ด้วย role `club_app` ที่มีสิทธิ์เฉพาะคำสั่งที่ใช้จริงรายตาราง ([docs/security.md](docs/security.md) หัวข้อย่อย Database role ของ api) ส่วน migrate ใช้เจ้าของ DB ตารางใหม่หรือคำสั่งชนิดใหม่ (เช่น `UPDATE`/`DELETE` ตารางที่เดิมไม่มี) ต้อง `GRANT` ใน migration ใหม่และแก้ `EXPECTED_PRIVILEGES` ใน `apps/api/test/db-role.test.ts` ในงานเดียวกัน ให้เท่าที่ api ใช้เท่านั้น ห้ามให้ api ต่อด้วยเจ้าของ DB และห้าม grant `UPDATE`/`DELETE` บน `registration_events` เทสต์ต่อด้วย `club_app` อยู่แล้ว (`appConnectionUri`) งาน fixture ที่ api ไม่ทำ (`TRUNCATE`) ใช้ `truncateAsOwner`
- ทุก transaction ต้อง `COMMIT` หรือ `ROLLBACK` เสมอ (ใช้ `try/finally` คืน client เข้า pool)
- ตั้ง `statement_timeout` และ `idle_in_transaction_session_timeout` กัน query ค้าง
- Index ทุก foreign key และคอลัมน์ที่ใช้ filter บ่อย ตรวจ query หนักด้วย `EXPLAIN`
- ไม่ใช้ `SELECT *` ใน query ของ app ระบุคอลัมน์

### API
- Error ใช้รูปแบบเดียวทั้งระบบ (เช่น `{ code, message }`) และ HTTP status ที่ถูกความหมาย (`400` validation, `401`, `403`, `404`, `409` ชน rule/ซ้ำ)
- Endpoint เขียนรับ `idempotency_key` Endpoint อ่านต้องไม่มี side effect
- Log แบบ structured JSON (pino ของ Fastify) มี request id ไม่ log secret/PII
- Config ทั้งหมดอ่านจาก env แล้ว validate ด้วย Zod ตอน boot ถ้าขาดให้ล้มทันที (fail fast)

### Testing
- โครง Arrange–Act–Assert เทสต์ 1 ตัวพิสูจน์ 1 เรื่อง ชื่อเทสต์บอกพฤติกรรม
- เทสต์ต้องไม่พึ่งลำดับกันและไม่แชร์ข้อมูลข้ามเทสต์ (แยก DB/transaction ต่อเทสต์หรือต่อ suite)
- Bug ที่แก้ต้องมีเทสต์ที่ fail ก่อนแก้ แล้วผ่านหลังแก้
- Frontend: เทสต์พฤติกรรมที่ผู้ใช้เห็น (Testing Library) ไม่เทสต์ implementation

### Git / ทำงานร่วมกัน
- Commit ตาม Conventional Commits (เสนอ) เช่น `feat(api): add register endpoint`, `fix(db): ...`, `test: ...`, `docs: ...`
- ทำงานบน feature branch แล้วเปิด PR เข้า `main` ไม่ push งานโค้ดตรงเข้า `main` (เอกสารตั้งต้นช่วงแรก commit ตรงมาแล้ว)
- 1 PR = 1 เรื่อง เล็กพอรีวิวได้ มีคำอธิบายว่าเปลี่ยนอะไรและทดสอบอย่างไร
- ห้าม force push `main` ห้าม commit secret ถ้าเผลอ commit ต้อง rotate secret นั้นทันที (ลบจาก history ไม่พอ)
