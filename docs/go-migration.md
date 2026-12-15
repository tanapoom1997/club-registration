# แผนย้าย api เป็น Go

**สถานะ:** G0 ผ่านแล้ว (2026-12-04) G1 ทำแล้ว (2026-12-05 ดู [ผล G1](#ผล-g1)) G2 ทำแล้ว (2026-12-09 ดู [ผล G2](#ผล-g2)) G3 ทำแล้ว (2026-12-14 ดู [ผล G3](#ผล-g3)) G4 ทำแล้ว (2026-12-14 ดู [ผล G4](#ผล-g4)) G5 ทำแล้ว (2026-12-15 ดู [ผล G5](#ผล-g5)) ต่อไป G6 (ตัดสินใจย้ายเมื่อ 2026-12-04) เอกสารนี้เป็นแผน ไม่ใช่สเปกของระบบ จนกว่าจะถึง PR สุดท้าย (G9) README และ CLAUDE.md ยังอธิบายระบบ Node ที่ใช้อยู่จริง

## เหตุผลและขอบเขต

ย้ายเพราะเจ้าของโปรเจกต์อยากเขียน Go **ไม่ใช่เพราะ performance** คอขวดที่คาดไว้คือ argon2 ตอน login (ใช้ CPU เท่ากันทุกภาษา) และ advisory lock ต่อรอบที่ DB (ทำให้ write ในรอบเดียวกันต้องต่อคิวโดยตั้งใจ) ทั้งสองอย่างไม่เปลี่ยนเมื่อเปลี่ยนภาษา ยังไม่มีตัวเลขจาก load test ที่บอกว่า Node เป็นคอขวด ตัวเลขขนาด image หรือ RAM ในเอกสารนี้จึงเป็นการประเมินทั้งหมด

ยังไม่ได้ pilot ไม่มีข้อมูลจริงที่ต้องย้าย จึงเขียนใหม่ตรงๆ ได้ ไม่ต้องรัน Node กับ Go คู่กันใน production

| ส่วน | หลังย้าย |
|---|---|
| `apps/api` (Fastify, ~9.5k บรรทัด) | เขียนใหม่เป็น Go แล้วลบทิ้ง |
| `apps/api/test` (Vitest, ~20k บรรทัด) | เขียนใหม่เป็น `go test` + testcontainers-go |
| `apps/api/migrations/*.sql` | ใช้ไฟล์เดิม ไม่แก้ (migration เป็น forward-only) |
| `apps/web` (React) | ไม่แก้ ถ้า API ตอบหน้าตาเหมือนเดิมทุกไบต์ที่ web อ่าน |
| `packages/shared` (Zod) | คงไว้ให้ web ใช้ และเป็นสเปกของ request/response ที่ Go ต้องตรงตาม |
| `e2e/` (Playwright) | ตัวเทสต์ใช้ต่อ แก้แค่ `global-setup.ts` |
| image `web` (Caddy) | ไม่แก้ |
| `scripts/backup.sh`, `restore.sh` | ไม่แก้ (ใช้ `pg_dump` ไม่เกี่ยวกับภาษาของ api) |

**ลำดับกับงานอื่น:** ทำแผนนี้ให้จบก่อน O4/O5 และ Q6 ต้องรันกับ build ของ Go ไม่อย่างนั้นตัวเลข load test จะใช้กับระบบจริงไม่ได้

## หลักการ

1. **HTTP contract ตอนนี้คือสเปก** web เป็นผู้ใช้ API คนเดียว ทุกขั้นของ Go จึงมีเป้าเดียวคือตอบเหมือน Node ทุก endpoint ถ้าเจอพฤติกรรมของ Node ที่ดูผิด ให้จดไว้แล้วแก้หลัง cutover ไม่แก้ระหว่างย้าย จะได้เทียบสองเวอร์ชันได้ตรงตัว
2. **โค้ด Node คือสเปกที่ละเอียดที่สุด** แต่ละขั้นระบุไฟล์ Node ที่ต้องอ่านไว้ ส่วนเอกสารนี้ไม่ลอกรายละเอียดมา
3. **เทสต์ย้ายตามโค้ดทุกตัว** โดยเฉพาะ regression test ของทุก commit `fix(...)` และ concurrency test (กฎข้อ 4 ใน CLAUDE.md ใช้กับ Go เหมือนเดิม)
4. **กฎใน CLAUDE.md ยังใช้ทุกข้อ** ยกเว้นข้อที่ผูกกับ TypeScript ตรงๆ (code style, `tsc`) โค้ด Go เขียนตามหัวข้อ [Code style (Go)](../CLAUDE.md#code-style-go-idiomatic-go) ใน CLAUDE.md ตั้งแต่ G1 กฎข้อ 1, 3, 4, 5, 7, 8, 10 ต้องคงไว้ครบ
5. **1 PR = 1 ขั้น** แต่ละขั้น merge เข้า `main` ได้โดยไม่ทำให้ระบบ Node เสีย (Go อยู่ในโฟลเดอร์ของตัวเองจนถึง G9)

## Contract ที่ต้องรักษา

จุดที่ Go ตอบต่างจาก Node ได้โดยไม่มีใครสังเกต จนกว่า web จะพัง:

**Response**

- **เวลา:** Node ส่ง `Date` เป็น `toISOString()` คือมิลลิวินาที 3 หลักและลงท้าย `Z` เสมอ (`2026-12-04T03:00:00.000Z`) ส่วน `time.Time` ของ Go ส่ง RFC 3339 แบบตัดศูนย์และอาจมี timezone ต้องมี type เวลาของตัวเองที่ marshal เป็นรูปแบบเดียวกับ Node
- **`null` กับไม่มี field:** Node ส่ง `null` ตรงไหน Go ต้องส่ง `null` ตรงนั้น (ห้ามใช้ `omitempty` กับ field ที่ Node ส่ง `null`) และ field ที่ Node ไม่ส่งก็ต้องไม่ส่ง
- **ชื่อ key:** camelCase ทุกตัว ใส่ json tag ทุก field
- **id:** ทุกตารางใช้ `integer` จึงเป็นตัวเลขใน JSON เหมือนกันทั้งสองภาษา (ไม่มี `bigint` ที่ `pg` จะส่งเป็น string)
- **Error:** รูปแบบ `{ code, message }` และ HTTP status ตาม `apps/api/src/errors.ts` code ทั้งหมดนิยามใน `ERROR_CODES` ของ `packages/shared` Go ต้องมีตารางเดียวกันที่เดียว และไม่ส่ง stack trace หรือข้อความของ DB ให้ client
- **Header:** header ที่ `@fastify/helmet` ใส่ และ header ของ cookie session (flag `HttpOnly`/`Secure`/`SameSite`/`Path`/อายุ) ต้องตรงกัน `scripts/smoke-images.sh` ตรวจ header บางตัวอยู่ ให้ใช้เป็นตัวเทียบ

**Request (เสี่ยงที่สุด เพราะผิดแล้วเงียบ)**

- **field เกิน:** Zod แบบ strict ปฏิเสธ field ที่ไม่รู้จัก (เช่น `studentId`, `grade` ใน request ของนักเรียน ซึ่งเป็นส่วนหนึ่งของกฎข้อ 5) แต่ `encoding/json` ของ Go ข้ามไปเฉยๆ ต้องใช้ `Decoder.DisallowUnknownFields()` ทุก request
- **ตัวพิมพ์ของ key:** `encoding/json` จับคู่ key แบบไม่สนตัวพิมพ์ (`StudentID` ตรงกับ field `studentId`) ต้องมีเทสต์ว่า key ผิดตัวพิมพ์ถูกปฏิเสธ หรือ decode เป็น `map` แล้วตรวจ key ก่อน
- **PATCH สามสถานะ:** ไม่ส่ง field, ส่ง `null` และส่งค่า มีความหมายต่างกัน เช่น `maxActive: null` คือปิดคิว แต่ไม่ส่ง `maxActive` คือคงค่าเดิม Go ต้องมี type ที่แยกสามสถานะนี้ได้ (pointer ธรรมดาแยกไม่ได้)
- **ค่าว่าง ช่องว่าง และการ normalize:** login ID เป็นตัวเล็ก รหัสชุมนุมเป็นตัวใหญ่ ตัดช่องว่าง ปฏิเสธอักขระควบคุม ฯลฯ ตามที่ schema ใน `packages/shared/src` ทำ
- **query และ params:** การแปลงตัวเลข (`z.coerce`) และค่าที่ไม่ใช่ตัวเลขต้องได้ `400 validation_error` เหมือนเดิม

**Golden vectors ของ `packages/shared`**

กฎ validate และ normalize ใน Zod (รวม cell ของ Excel ตอน import) ต้องมีสองชุด คือ Zod สำหรับ web และ Go สำหรับ api ถ้าเขียนแยกกัน สองชุดจะค่อยๆ ไม่ตรงกัน ให้แปลงเคสในเทสต์ของ `packages/shared/test/` เป็นไฟล์ JSON (input → ผลที่คาด หรือ error ที่คาด) ไว้ใน `packages/shared/test/vectors/` แล้วให้ทั้ง Vitest ของ shared และ `go test` อ่านไฟล์เดียวกัน การ export Zod เป็น JSON Schema (`z.toJSONSchema` ของ Zod 4) ช่วยเรื่องรูปร่างของ response ได้ แต่ไม่ครอบคลุม transform/normalize จึงใช้แทน vectors ไม่ได้

## การตัดสินใจที่ต้องยืนยัน

แต่ละข้อมีค่าเริ่มต้น ถ้าไม่เปลี่ยนจะทำตามนั้น

**ตัดสินแล้ว (2026-12-05):** D2, D4, D5 และ D6 ผู้ใช้เลือกค่าเริ่มต้นทั้งหมด คือโฟลเดอร์ `apps/api-go/` ชื่อ env เดิมยกเว้น `APP_ENV` แทน `NODE_ENV` คำสั่ง Go ห่อด้วย `apps/api-go/package.json` และ dependency ตามตารางด้านล่างเท่านั้น (ตัวที่ไม่อยู่ในตารางต้องถามก่อน) ส่วน D1 และ D3 ยังเป็นค่าเริ่มต้นที่รอยืนยันก่อน G9

| # | เรื่อง | ค่าเริ่มต้น | ทางเลือก |
|---|---|---|---|
| D1 | ลบ `apps/api` (Node) เมื่อไหร่ | ใน PR ของ G9 หลัง Go ผ่าน E2E ครบ โดย tag `node-api-final` ไว้ก่อนลบ | ลบทันทีบน branch ยาวแยกจาก `main` (ต้องอ่านโค้ดเก่าผ่าน `git show` ตลอด) |
| D2 | โฟลเดอร์ของ Go (**ตัดสินแล้ว: ค่าเริ่มต้น**) | `apps/api-go/` ระหว่างย้าย แล้วย้ายเป็น `apps/api/` ใน G9 | ใช้ `apps/api-go/` ต่อไปหลัง cutover |
| D3 | E2E ระหว่างย้าย | รัน E2E กับ Go ครั้งเดียวตอน G9 ระหว่างทางพึ่ง integration test ของ Go ที่ย้ายมาจาก Vitest | ให้ proxy แบ่ง path ไป Go/Node แล้วรัน E2E ทุกขั้น (ต้องทำ JWT/cookie ให้ตรงกันตั้งแต่ G2 และ setup ซับซ้อนขึ้น) |
| D4 | ชื่อ env (**ตัดสินแล้ว: ค่าเริ่มต้น**) | คงชื่อเดิมทุกตัว ยกเว้น `NODE_ENV` เปลี่ยนเป็น `APP_ENV` (ยังไม่มี production จึงเปลี่ยนได้ฟรี) | คง `NODE_ENV` ไว้ |
| D5 | คำสั่งในเครื่องและ CI (**ตัดสินแล้ว: ค่าเริ่มต้น**) | ห่อคำสั่ง Go ด้วย `apps/api-go/package.json` (`test`, `test:coverage`, `typecheck` = `go vet`, `build`, `lint`) ให้ `pnpm test`, `pnpm typecheck` ฯลฯ ที่ root ยังเป็นคำสั่งเดียวตามกฎของ CI | แยกคำสั่ง Go ออกมาแล้วแก้กฎใน CLAUDE.md |
| D6 | Go dependency (**ตัดสินแล้ว: ค่าเริ่มต้น**) | ตามตารางด้านล่าง (ต้องอนุมัติ เพราะ CLAUDE.md ห้ามเพิ่ม dependency ใหญ่โดยไม่ถาม) | |

### Go dependency ที่เสนอ

ใช้ stdlib ก่อน เพิ่ม library เฉพาะที่เขียนเองแล้วเสี่ยงกว่า

| งาน | เสนอ | หมายเหตุ |
|---|---|---|
| HTTP router | `net/http` (`ServeMux` แบบมี method และ path pattern) | ไม่ใช้ framework |
| Postgres | `github.com/jackc/pgx/v5` (+ `pgxpool`) | ตัวแทน `pg` ใช้ SQL ตรงและ parameterized เหมือนเดิม ไม่มี ORM |
| Migration | runner เขียนเอง | อ่านไฟล์ `.sql` เดิม (ส่วน `-- Up Migration`) และตาราง `pgmigrations` เดิมของ node-pg-migrate ถ้าใช้ goose ต้องแก้หัวไฟล์ migration ที่ commit แล้ว ซึ่งขัดกฎ forward-only |
| JWT | `github.com/golang-jwt/jwt/v5` | บังคับ HS256 ตอน verify |
| argon2id | `golang.org/x/crypto/argon2` | เก็บ PHC string รูปแบบเดิม (`apps/api/src/auth/password.ts`) |
| เทียบรหัสแบบ constant time | `crypto/subtle` | stdlib |
| Rate limit | เขียนเอง (in-memory ต่อ key) หรือ `golang.org/x/time/rate` | ต้องได้ผลเหมือน `@fastify/rate-limit` ที่ตั้งไว้ราย route |
| Log | `log/slog` (JSON) | request id และไม่มี PII ตามกฎข้อ 10 |
| Multipart | `mime/multipart` + `http.MaxBytesReader` | |
| Excel | `github.com/xuri/excelize/v2` (BSD-3) | ผ่าน G0 ดึง module ทางอ้อม 8 ตัว (x/crypto, x/net, x/text, mscfb/msoleps ฯลฯ) |
| PDF: วางตัวอักษร | `github.com/go-text/typesetting` (Unlicense/BSD-3) | ผ่าน G0 shaping เหมือน pdfkit (HarfBuzz ที่เขียนด้วย Go ไม่ใช้ cgo) |
| PDF: เขียนไฟล์ | เขียนเอง | ไม่มี library ที่ผ่าน G0 ดู [ผล G0](#ผล-g0) |
| PDF: subset ฟอนต์ | เขียนเอง (ประเมินราว 150 บรรทัด) | ทางเลือกคือ `tdewolff/font` (MIT) แต่ดึง `golang/freetype` ที่ต้องใส่ credit ตาม FTL |
| ตัดข้อความตาม grapheme | `github.com/rivo/uniseg` (MIT) | แทน `Intl.Segmenter` ใน `fitWidth` |
| เทสต์ | `testcontainers-go` (โมดูล postgres) | ห้าม mock Postgres เหมือนเดิม |
| เครื่องมือ (ไม่อยู่ใน binary) | `golangci-lint`, `govulncheck` | |

## ขั้นตอน

แต่ละขั้นคือ 1 PR (หรือแตกย่อยได้ถ้าใหญ่) ระบุไฟล์ Node ที่เป็นสเปก เทสต์ที่ต้องย้าย และเกณฑ์ว่าเสร็จ ไฟล์ทั้งหมดอยู่ใต้ `apps/api/src/` และ `apps/api/test/` เว้นแต่ระบุไว้

### G0: spike ก่อนตัดสินใจลงแรงเต็ม (go/no-go)

ทำเป็นโปรแกรมทดลองนอก repo หรือใน branch ที่ไม่ merge ถ้าข้อ 1 ไม่ผ่านและไม่มีทางแก้ที่รับได้ ให้หยุดและทบทวนแผนนี้

1. **PDF ภาษาไทย** สร้างรายชื่อด้วยฟอนต์ Sarabun เดิม ใช้ชื่อที่มีสระบน สระล่าง และวรรณยุกต์ซ้อน (เช่น ชื่อที่มี "ญ", "ฐ", สระอุ/อู ใต้พยัญชนะที่มีหาง และไม้เอก/โท บนสระอิ/อี) แล้วเทียบกับไฟล์ที่ `pdfkit` สร้าง เกณฑ์ผ่าน:
   - สระและวรรณยุกต์อยู่ตำแหน่งเดียวกับของ `pdfkit` เมื่อดูด้วยตา
   - วัดความกว้างของข้อความได้ถูกต้องหลัง shaping เพราะ `name-list-pdf.ts` ตัดชื่อที่ยาวเกินช่องแล้วต่อ "…" และตัดบรรทัดหัวรายงานที่ช่องว่าง
   - copy ข้อความจาก PDF แล้วได้ภาษาไทยที่ถูกต้อง (ต้องมี ToUnicode) ไม่อย่างนั้นเทสต์ที่อ่านข้อความจาก PDF ทำไม่ได้ (`test/support/pdf.ts` อ่านรูปแบบของ `pdfkit` อย่างเดียว ต้องเขียนใหม่อยู่แล้ว)

   library ที่ควรลอง: library PDF ของ Go ที่รองรับ OpenType shaping หรือ library ที่วางตัวอักษรเองร่วมกับ `github.com/go-text/typesetting` (HarfBuzz ที่เขียนด้วย Go) ระวังว่า fpdf ไม่วางสระ/วรรณยุกต์ให้
   **ทางสำรองถ้าไม่ผ่าน:** เรียก Chromium แบบ headless สร้าง PDF จาก HTML (image ใหญ่ขึ้นมาก) หรือเก็บ service PDF ตัวเล็กที่เป็น Node ไว้ตัวเดียว ทั้งสองทางควรถามก่อนเลือก
2. **Excel ด้วย excelize** อ่านไฟล์จาก `generate-sample-import` และไฟล์ทดสอบใน `test/` แล้วได้ผลเหมือน `exceljs` โดยเฉพาะเรื่องที่เพิ่งแก้: การปฏิเสธ zip ที่ขนาดหลังแตกไม่ตรงกับที่ตรวจไว้ (#96) และเลขที่มี 0 นำหน้าที่ต้องอ่านตามที่ Excel แสดง (#97) รวมทั้งเขียนไฟล์ export ที่เปิดใน Excel แล้วหน้าตาเหมือนเดิม
3. **argon2** hash จาก Go verify กับ Node ได้ และกลับกัน (ด้วย PHC string เดียวกัน) แม้ยังไม่มีข้อมูลจริง แต่ข้อนี้ทำให้ E2E กับ seed ใช้ hash ร่วมกันได้

#### ผล G0

**ผ่านทั้งสามข้อ (2026-12-04)** ทดลองด้วย Go 1.27.4 ใน module ทดลองแยกต่างหาก (branch `spike/go-g0` ไม่ merge) ข้อมูลทั้งหมดเป็นข้อมูลสมมติ dependency ที่ลองยังไม่ได้เพิ่มเข้าโปรเจกต์ รออนุมัติตาม D6

| ข้อ | ผล | ใช้อะไร |
|---|---|---|
| PDF ภาษาไทย | ผ่าน ต้องเขียนตัวเขียน PDF เอง | `go-text/typesetting` + writer ของเราเอง |
| Excel | ผ่าน | `excelize` |
| argon2 | ผ่าน | `golang.org/x/crypto/argon2` |

**PDF:** สร้างรายชื่อสมมติชุดเดียวกัน (53 คน 2 ชุมนุม มีชื่อที่มี ปิ่น ที่ ปี่ ฝั่ง ฟื้น ฬิ่น ญู ฐุ ฎุ ก่/กี่ น้ำ ค่ำ ทำ ศักดิ์ ชื่อที่ต้องตัด "…" และหัวข้อที่ต้องตัดบรรทัด) ด้วย `name-list-pdf.ts` จริงเป็นต้นแบบ แล้วเทียบกับ Go สามแบบ

- `go-pdf/fpdf` **ไม่ผ่าน**: ไม่มี shaping วรรณยุกต์ทับสระบน ไม่หลบหางของ ป ฝ ฟ ฬ และ ญ ฐ ไม่ตัดหาง
- `tdewolff/canvas` **ไม่ผ่าน**: shaping ถูก แต่ตัวเขียน PDF ทิ้ง offset ของเครื่องหมาย และ copy ข้อความแล้วตัวอักษรบางตัวหาย (และดึง `golang/freetype` ที่เป็น FTL/GPLv2 มาด้วย)
- `go-text/typesetting` + writer เอง **ผ่านทุกเกณฑ์**: ตำแหน่งทุก glyph ต่างจาก pdfkit ไม่เกิน 0.001 pt, ทั้ง 297 บรรทัดตรงกับ pdfkit (จุดตัด "…", การตัดบรรทัดหัวข้อ, การขึ้นหน้าใหม่) และมี ActualText แบบเดียวกับ pdfkit ทำให้ `test/support/pdf.ts` อ่านข้อความได้ตรงกับ pdfkit 297/297 บรรทัด writer (Type0 / CIDFontType2 / Identity-H, ฝังฟอนต์ TrueType, ToUnicode, ActualText) ใน spike ใช้ราว 320 บรรทัด และโค้ดเชื่อมกับ shaping ราว 90 บรรทัด ไม่รวม layout

ทางสำรอง (ไม่ต้องใช้แล้ว แต่จดไว้): แก้ (fork) canvas ให้ใช้ offset และ map glyph ทางเลือกใน ToUnicode หรือเก็บ pdfkit เป็น service Node ตัวเล็กเฉพาะ export PDF

**Excel:** port `workbook.ts` เป็น Go บน excelize แล้วเทียบแบบ deep-equal กับ `readImportWorkbook` ของ Node ตรงกันทุกไฟล์ ทั้งไฟล์จาก `generate-sample-import` และไฟล์ที่รวมเคสยาก (เลขรูปแบบ `00000` ตาม #97 ทั้งตัวเลขและสูตร, rich text, สูตรที่มี/ไม่มีค่าที่คำนวณไว้, เซลล์ error, วันที่, hyperlink, ทศนิยม, `1e21`, หัวคอลัมน์มีช่องว่าง, คอลัมน์ซ้ำ) zip อันตรายในเทสต์ของ `xlsx-file.test.ts` (#96) ได้ error code ปลายทางเหมือน Node ทุกเคส เพราะใน Go ตัว guard กับ excelize ใช้ `archive/zip` ตัวเดียวกันอ่าน byte ชุดเดียวกัน ส่วนการเขียน excelize ทำได้ครบทุกอย่างที่ template และ export ใช้ และเก็บข้อความที่ขึ้นต้นด้วย `=` เป็นข้อความ ไม่ใช่สูตร

**argon2:** hash จาก `password.ts` verify ใน Go ได้และกลับกัน ทั้งรหัสอังกฤษและไทย PHC string ตรงกันทุกส่วน (`v=19`, base64 ไม่มี padding, memory เป็น KiB)

**สิ่งที่ G0 เจอและต้องทำในขั้นหลัง:** ใส่ไว้ใน G7 และ G8 ด้านล่างแล้ว

### G1: โครงพื้นฐาน

- **สเปก:** `config.ts`, `db.ts`, `db-role.ts`, `log.ts`, `errors.ts`, `routes/health.ts`, `migrate.ts`, `run-migrations.ts`, `server.ts`, `app.ts` (ลำดับ hook และ header)
- **ทำ:** `apps/api-go/` พร้อม `go.mod`, `cmd/club-api` มี subcommand `serve`, `migrate`, `healthcheck` อ่าน env แล้วล้มทันทีถ้าค่าผิด ตั้ง pool, `statement_timeout`, `idle_in_transaction_session_timeout` ทำ log JSON ที่มี request id, รูปแบบ error เดียวทั้งระบบ, header แบบ helmet, body limit 64 KiB, รับ SIGTERM แล้วปิดอย่างนุ่มนวล, migrate ใช้ไฟล์ SQL และตาราง `pgmigrations` เดิม และตั้งรหัส `club_app` จาก `APP_DB_PASSWORD` เหมือน `migrate.ts`
- **เทสต์ที่ย้าย:** `config`, `logging`, `health`, `migrate`, `db-role` (ตรวจสิทธิ์ของ `club_app` ตาม `EXPECTED_PRIVILEGES`), `schema` และ helper ใน `test/support/postgres.ts` (ต่อด้วย `club_app`, `truncateAsOwner`)
- **ทำเพิ่ม:** stage `api-go` ใน `Dockerfile` (distroless nonroot) กับ job CI ที่รัน `go vet`, `golangci-lint`, `go test` พร้อม coverage threshold และ `govulncheck` ใน `audit.yml` และ Dependabot `gomod`
- **เสร็จเมื่อ:** `pnpm test` ที่ root รันเทสต์ของ Go ด้วย และ CI เขียว

#### ผล G1

**ทำแล้ว (2026-12-05)** โครงอยู่ที่ `apps/api-go/`: `cmd/club-api` (subcommand `serve`, `migrate`, `healthcheck`), `internal/config`, `internal/db` (pool, `Querier`, `WithTx`, role ของ `club_app`), `internal/migrate`, `internal/httpapi`, `internal/logging`, `internal/apperr` และ `internal/pgtest` (helper ของเทสต์ ใช้ `postgres:18-alpine` และต่อด้วย `club_app` เหมือน Node) dependency ตรงมีแค่ `pgx/v5` และ `testcontainers-go` (โมดูล postgres) ตาม D6

- **migration ที่ฝังใน binary:** `//go:embed` อ่านไฟล์นอกโฟลเดอร์ของ module หรือตาม symlink ไม่ได้ จึง copy ไฟล์ `.sql` ทั้งชุดจาก `apps/api/migrations/` ไปไว้ที่ `apps/api-go/migrations/` แบบไม่แก้สักไบต์ (`go generate ./migrations` ทำให้) แล้วให้ `TestCopiesMatchNode` ล้มทันทีที่สองโฟลเดอร์ต่างกัน ซึ่งรันใน `pnpm test:coverage` ของ CI อยู่แล้ว เทสต์นี้และไฟล์ต้นทางหายไปพร้อม `apps/api` ใน G9
- **runner เขียนเองแบบ node-pg-migrate 9:** ตาราง `pgmigrations` เดิม, advisory lock `7241865325823964` แบบ `pg_try_advisory_lock` (ไม่รอ), เรียงไฟล์ตามเลขนำหน้า, ปฏิเสธเมื่อ migration ที่ยังไม่รันมาก่อนตัวที่รันแล้ว, 1 transaction ต่อ 1 ไฟล์ และตัดส่วน `-- Up Migration` ด้วย regex เดียวกัน มีเทสต์ที่รัน `migrate.ts` ของ Node จริงแล้วยืนยันว่าฐานที่ Node migrate แล้ว Go ไม่มีอะไรต้องทำ และกลับกัน และ `pg_dump --schema-only` ของสองฐานเหมือนกัน
- **เครื่องมือ:** pin เวอร์ชันใน `apps/api-go/package.json` แล้วรันด้วย `go run <module>@<version>` (golangci-lint 2.15.0, govulncheck 1.10.0) คำสั่งเดียวกันทั้งในเครื่องและ CI ไม่ต้องติดตั้งเอง checksum ตรวจผ่าน sum.golang.org ข้อเสียคือ Dependabot ไม่อัปเดตเวอร์ชันพวกนี้ให้ ต้องแก้เอง govulncheck สแกน `./...` ซึ่งรวม `internal/pgtest` และ testcontainers (เหมือน `pnpm audit` ที่รวม devDependencies) จึงอัปเดต `klauspost/compress` และ `otel` ที่ testcontainers ดึงมาเป็นเวอร์ชันที่แก้ GO-2026-6865 กับช่องโหว่ของ otel แล้ว coverage ใช้ `scripts/test-coverage.sh` (นับข้าม package ยกเว้น `internal/pgtest`) ได้ 93.9% ตั้งพื้นไว้ 93%
- **วิธีเทียบ contract:** รัน api ของ Node จริง (Node 24, `NODE_ENV=production`, ต่อด้วย `club_app`) กับ Postgres ชั่วคราว ยิง request ราว 90 แบบ (route ไม่มี, method ผิด, path ไม่สะอาด, JSON เสีย, body เกิน 64 KiB, content type ต่างๆ, prototype poisoning, DB ล่ม) แล้วจดสถานะ body header และ `Connection: close` ลงเป็นตารางใน `internal/httpapi/parity_test.go` ส่วน env จดผลของ `loadConfig` 237 กรณีและ `loadMigrateConfig` 9 กรณีไว้ใน `internal/config/testdata/node-vectors.json` (ข้อมูลสมมติทั้งหมด) และตาราง error code/status/message ตรวจกับ `packages/shared/src/error.ts` และ `apps/api/src/errors.ts` โดยตรง
- **helper decode request:** `decode` ตรวจ key ตรงตัวพิมพ์ (key ผิดตัวพิมพ์คือ key ที่ไม่รู้จัก), strict ปฏิเสธ key เกิน, plain object ตัดทิ้ง, JSON ต่อท้าย/`__proto__` ได้ 400 `bad_request` เหมือน Fastify และ `Optional[T]` แยก ไม่ส่ง/`null`/ค่า

ต่างจาก Node โดยตั้งใจหรือเลี่ยงไม่ได้ (จดไว้ตามหลักการข้อ 1 ยังไม่แก้ฝั่ง Node):

- path ที่ percent-encoding เสีย (`/api/%zz`) Go ตอบ `400` text/plain ของ `net/http` เอง ส่วน Node ตอบ `400` JSON รูปแบบภายในของ Fastify (`FST_ERR_BAD_URL`) ทั้งคู่ไม่ใช่รูปแบบ `{ code, message }` ของเรา
- reason phrase ของ 413 คือ `Request Entity Too Large` (Node: `Payload Too Large`) status เดียวกัน และ Go ไม่ส่ง header `Keep-Alive: timeout=72` (HTTP/1.1 keep-alive อยู่แล้ว ตั้ง `IdleTimeout` 72 วินาทีเท่า Fastify)
- JSON ที่ Go เขียนยัง escape U+2028/U+2029 เป็น `\u2028` (Node ไม่ escape) ค่าหลัง parse เท่ากัน ส่วน `<`, `>`, `&` ไม่ escape เหมือน Node แล้ว
- log เป็น `slog` JSON (`time` แบบ ISO มิลลิวินาที, `level` ตัวเล็ก) ไม่ใช่ pino (เลข level, `pid`, `hostname`) แต่ key ที่มีความหมายเหมือนเดิม (`reqId`, `req`, `res.statusCode`, `responseTime`, `err.code`/`constraint`/`table`) และ error ของ Go ไม่มี stack ยกเว้น panic
- pool ของ pgx ใช้ `sslmode=prefer` เป็นค่าเริ่มต้น (ลอง TLS ก่อนถ้า server รองรับ) ส่วน node-postgres ไม่ใช้ TLS ถ้า URL ไม่สั่ง Postgres ใน compose ไม่เปิด TLS จึงได้ผลเดียวกัน

เรื่องที่ขั้นหลังต้องรู้:

- Zod `int()` รับ `1.0` แต่ `encoding/json` ไม่ยอม decode `1.0` เป็น `int` ตอนทำ schema จริง (G3 เป็นต้นไป) ต้องมี type ตัวเลขของตัวเองหรือ golden vector ของกรณีนี้
- pgx ใส่ค่าลงข้อความ error เมื่อ encode argument หรือ scan column ไม่ได้ `logging.Err` จึงซ่อนข้อความสองแบบนี้ไว้ด้วย (นอกจาก data exception ของ Postgres)
- ลำดับ hook ของ Fastify: parse body ก่อน guard เสมอ (`router.handle` ทำแล้ว: JSON เสียได้ 400 แม้ไม่ได้ login) ส่วน guard ของ route admin และนักเรียนเป็น `preValidation` ซึ่งมาก่อน validate (ไม่ login แล้วส่ง field เกินได้ 401 ไม่ใช่ 400) แต่ `/auth/change-password` ใช้ guard แบบ `preHandler` ซึ่งมาหลัง validate ต้องคงลำดับของแต่ละ route ตอน port

### G2: Auth และบัญชี

- **สเปก:** `auth/` ทั้งโฟลเดอร์, `concurrency-limit.ts`, `http/same-origin.ts`, `routes/auth.ts`, `create-admin.ts`, `seed-dev.ts`, `dev/demo-accounts.ts`, [docs/security.md](security.md)
- **ทำ:** argon2id พารามิเตอร์เดิม (19 MiB, 2 passes, 1 lane) และ PHC string รูปแบบเดิม, จำกัดการ hash พร้อมกันด้วย semaphore แทน `concurrency-limit.ts`, JWT HS256 ใน cookie พร้อม `session_version`, `guard()` ที่ตรวจ role จาก JWT เท่านั้น (กฎข้อ 5), rate limit ของ login ตามที่ตั้งไว้ราย route, `assertSameOrigin`, subcommand `create-admin` และ `seed-dev` (ไม่ยอมรันเมื่อ `APP_ENV=production`)
- **เทสต์ที่ย้าย:** `auth`, `password`, `concurrency-limit`, `same-origin`, `create-admin`, `demo-accounts`
- **เสร็จเมื่อ:** login, `/auth/me`, เปลี่ยนรหัส และ logout ตอบเหมือน Node รวม header ของ cookie

#### ผล G2

**ทำแล้ว (2026-12-09)** dependency ที่เพิ่มตาม D6 มีแค่ `github.com/golang-jwt/jwt/v5` (v5.4.0) และ `golang.org/x/crypto/argon2` (x/crypto มีอยู่แล้วทางอ้อม เมื่อเป็น dependency ตรงจึงอัปเดตเป็น v0.60.0) rate limit เขียนเอง ไม่ใช้ `x/time/rate`

- **package:** `internal/auth` (argon2id, login/เปลี่ยนรหัส/logout, token และ cookie ของ session, `CreateAdmin`, schema ของ login ID), `internal/concurrency` (แทน `concurrency-limit.ts`), `internal/ratelimit` (แทน LocalStore ของ `@fastify/rate-limit`), `internal/jsstring` (`trim`/`toLowerCase` แบบ JavaScript ที่ Zod ใช้), `internal/demo` (บัญชี demo) และใน `internal/httpapi` มี route ของ auth, `guard`, `clientIP` (แทน `request.ip`) กับ `assertSameOrigin`
- **argon2 ทั้ง process จำกัด 4 งานพร้อมกัน:** Node รัน `crypto.argon2` บน thread pool ของ libuv ซึ่งมี 4 thread จึงไม่เคย hash เกิน 4 งานพร้อมกัน ส่วน Go รันบน goroutine ของแต่ละ request ถ้าไม่จำกัด login 450 คนพร้อมกันจะใช้ 450 × 19 MiB เกิน `mem_limit` 512 MiB ของ compose `auth.Hasher` จึงถือ semaphore 4 ช่อง (`DefaultHashSlots`) ที่ `serve` สร้างครั้งเดียว ทั้ง hash, verify และ `SpendVerifyWork` ต่อคิวตามลำดับที่มา (channel ของ Go ปลุก goroutine ที่รอตามลำดับ) `concurrency.Limit` ตัวเดียวกันใช้กับ `HASH_CONCURRENCY = 2` ของการออกรหัสใน G7 ซ้อนอยู่ข้างนอก
- **verify ใช้พารามิเตอร์ที่ hash ระบุ** เหมือน Node (`m`, `t`, `p` และความยาว tag) อ่านตัวเลขแบบ `Number()` (`v=019` คือ 19) และ base64 แบบ `Buffer.from` (ทิ้งตัวอักษรสุดท้ายที่ไม่ครบไบต์) hash ที่ไม่ใช่ PHC, version อื่น หรือ tag สั้นกว่า 16 ไบต์ ปฏิเสธหลังทำงานเท่า verify หนึ่งครั้งเหมือน Node ส่วนพารามิเตอร์ที่ argon2 ไม่รับ (salt สั้นกว่า 8 ไบต์, `t`/`p` เป็น 0, memory น้อยกว่า 8 KiB ต่อ lane) เป็น error (500) เหมือนที่ `crypto.argon2` throw
- **token:** sign ด้วย claims ลำดับเดียวกับ fast-jwt (`sub`, `role`, `sv`, `iat`, `exp`) token ที่ Go กับ Node ออกในวินาทีเดียวกันให้ผู้ใช้คนเดียวกันจึงเหมือนกันทุกไบต์ ตอน verify บังคับ HS256 แล้วตรวจ claims เองแบบ fast-jwt (`exp`/`nbf` ตรวจเฉพาะเมื่อมีและต้องเป็นตัวเลข เทียบเป็นมิลลิวินาที, header ที่มี `crit` ถูกปฏิเสธ) และ schema ของ payload แบบ Zod (`sv` ต้องเป็น safe integer ที่ไม่ติดลบ `0.0` ผ่าน)
- **cookie:** เขียน `Set-Cookie` เองตามลำดับ attribute ของ cookie@2 (`Max-Age` ก่อน `Path` ไม่มี `Expires` ตอนออก และ `Expires` ปี 1970 ตอนลบ) และอ่าน header `Cookie` แบบ `parseCookie` ของ cookie@2 (ตัวแรกชนะ ไม่ตัดเครื่องหมายคำพูด decode `%` เมื่อ decode ได้) แทน `r.Cookie` ของ `net/http` ซึ่งตัดเครื่องหมายคำพูดทิ้ง
- **rate limit:** fixed window ต่อ key นับเป็นมิลลิวินาทีแบบ `Date.now()` นับต่อแม้เกินแล้ว แต่ละ limiter จำ key ได้ 5000 ตัวแบบ LRU (ค่าเริ่มต้นของ plugin key ที่ถูกดันออกเริ่มนับใหม่ และเป็นเพดานหน่วยความจำ) ล็อกด้วย mutex ส่ง `Retry-After` อย่างเดียวตอน 429 (route ของ Node เรียก limiter เอง จึงไม่มี `X-RateLimit-*`) login ตรวจ limiter ต่อ IP (key ผ่าน `normalizeIP`: IPv6 เป็น /64) ก่อนต่อ IP + login ID (IP ดิบ + login ID ที่ normalize แล้ว) ทั้งคู่หลัง validate body ที่ผิด schema จึงไม่กินโควตา เปลี่ยนรหัสนับต่อ user id หลัง guard `TRUST_PROXY` ได้ค่า X-Forwarded-For ซ้ายสุดแบบ `@fastify/forwarded` เหมือนเดิม (README รายการที่ยังเปิดอยู่ข้อ 16 ยังไม่แก้)
- **guard:** route เรียก `a.guard(r, guardOptions{...})` เองตรงจุดที่ Node วาง hook ไม่ใช่ middleware เพราะลำดับต่างกันต่อ route (G3 เป็นต้นไปเรียกก่อน `decode` แทน `preValidation` ส่วน `/auth/change-password` เรียกหลัง `decode` แบบ `preHandler`) ลำดับคำตอบ `unauthorized` → `password_change_required` → `forbidden` และ DB ล่มเป็น 500 ไม่ใช่ 401 `student_profile_missing` ไม่ได้อยู่ใน guard ของ Node (มาจาก service ของนักเรียน) จึงไปทำใน G3
- **`create-admin`** เป็น subcommand ของ `club-api` (ต่อด้วย `club_app` อ่านแค่ `DATABASE_URL`) ผิด argument ได้ usage และ exit 2 ชนกับ role อื่น exit 1 เหมือน Node **`seed-dev`** อยู่ใน `cmd/club-dev` ซึ่ง `Dockerfile` ไม่ build (ไม่ใช้ build tag เพราะจะหลุดจาก `go vet`/lint/test/coverage) `scripts/smoke-images.sh` ตรวจว่า image `api-go` ตอบ `unknown command "seed-dev"` และมี binary เดียวคือ `club-api` และตรวจเพิ่มว่า admin ที่ `club-api create-admin` สร้างใน image login ได้ cookie หน้าตาเดียวกับ Node และ admin ที่ image ของ Node สร้าง login บน Go ได้
- **วิธีเทียบ:** ยิง request 130 แบบไปที่ api ของ Node จริง (`NODE_ENV=production`, ต่อด้วย `club_app`, Postgres ชั่วคราว ผู้ใช้สมมติ) และอีก 14 แบบด้วย `TRUST_PROXY=true` จดผลไว้ใน `internal/httpapi/testdata/node-auth-parity.json` แล้ว `TestAuthRoutesAnswerAsNode` ยิงลำดับเดียวกันไปที่ Go บนฐานที่มีผู้ใช้ชุดเดียวกัน (นาฬิกาหยุดนิ่ง) ต้องได้ status, body, header ที่ route ตั้ง และการปิด connection ตรงกันทุกตัว (ยกเว้น 5 แบบที่ยิง route ของ admin ซึ่งมาใน G5) ค่า `request.ip`, `normalizeIP` และ `new URL(origin).host` ของ Node จดเป็น vectors ใน `testdata/` ส่วน `TestSessionsAndHashesWorkAcrossTheNodeAndGoApis` รัน server ของ Node จริงคู่กับ Go บนฐานและ `JWT_SECRET` เดียวกัน: cookie ที่ฝั่งหนึ่งออกใช้กับอีกฝั่งได้ hash ที่ฝั่งหนึ่งสร้างอีกฝั่ง verify ได้ และ logout/เปลี่ยนรหัสฝั่งหนึ่งทำให้ session บนอีกฝั่งหลุด (ข้ามเมื่อไม่มี Node 24 ยกเว้นใน CI เหมือนเทสต์ interop ของ migrate) ทำให้ทางเลือก D3 ยังเปิดอยู่
- **ความยาวรหัสผ่านนับเป็น code point:** Zod 4.6 นับ `min`/`max` ของ string เป็น code point ไม่ใช่ UTF-16 unit (emoji 65 ตัวผ่าน `max(128)` ใน capture) Go จึงนับ rune
- coverage รวม 93.8% (พื้นยังเป็น 93%) เทสต์ที่ใช้ hash จริงใช้เวลาราว 160 ms ต่อ hash ภายใต้ `-race` เทสต์เทียบ Node จึงให้ผู้ใช้ใช้ hash พารามิเตอร์ต่ำสุด (verify ใช้พารามิเตอร์ที่ hash ระบุ ผลจึงเหมือนกัน) ส่วนเทสต์เรื่องเวลาและ interop ใช้พารามิเตอร์จริง

ต่างจาก Node โดยตั้งใจหรือเลี่ยงไม่ได้ (ยังไม่แก้ฝั่ง Node):

- Origin ที่ host ไม่ใช่ ASCII (`https://bücher.example`) Node แปลงเป็น punycode ก่อนเทียบ Go เทียบตามที่เป็น (Go ไม่มี IDNA ถ้าไม่เพิ่ม `golang.org/x/net`) Origin ที่ browser ส่งเป็น ASCII อยู่แล้ว ผลจึงต่างเฉพาะ request ที่ไม่ได้มาจาก browser ซึ่งไม่มี cookie ของผู้ใช้คนอื่นติดมา
- hash ที่ระบุ `p` เกิน 255 (x/crypto รับได้ถึง 255) หรือ memory เกิน 256 MiB (ใหญ่กว่า container) Go ตอบ 500 แทนที่จะคำนวณ api ไม่เคยเขียน hash แบบนั้น
- request ที่ client ปิดไปแล้วขณะรอคิว argon2 Go เลิกรอ (`ctx` จบ) Node hash ต่อจนเสร็จ
- JSON ที่มี lone surrogate (`"\ud800"`) `encoding/json` แปลงเป็น U+FFFD ส่วน JavaScript เก็บไว้ hash ได้ไบต์เดียวกัน (Node encode lone surrogate เป็น U+FFFD ตอนแปลงเป็น UTF-8) แต่ `currentPassword !== newPassword` ของการเปลี่ยนรหัสต่างกันได้ถ้าส่ง lone surrogate คนละตัว
- log `rejected session token` (ระดับ debug) มีข้อความ error ของ golang-jwt ไม่ใช่ของ fast-jwt ทั้งคู่ไม่มี token
- `create-admin` ที่ได้ option (`-x`) Go ตอบ usage และ exit 2 Node throw จาก `parseArgs` (exit 1 พร้อม stack) และ usage บอกชื่อ `club-api create-admin` แทน `pnpm --filter api create-admin`
- `seed-dev` หา root ของ repo จาก working directory ขึ้นไปจนเจอ `pnpm-workspace.yaml` (binary ของ Go ไม่มีไฟล์ source ให้อ้าง) ไฟล์และรูปแบบเหมือนเดิม ข้อความเมื่อรหัสหายบอกคำสั่งของ Go และ argument ผิดได้ usage (Node throw)

### G3: เครื่องยนต์ที่นั่ง (ลง/ยกเลิก/เปลี่ยน/waitlist)

หัวใจของระบบ ทำก่อน endpoint ของ admin เพราะการแก้ชุมนุม แก้รอบ และ import ล้วนเรียก promote engine เทสต์ในขั้นนี้เตรียมรอบและชุมนุมด้วย SQL โดยตรง

- **สเปก:** `services/round-lock.ts` (อ่านคอมเมนต์เรื่องลำดับ lock ทั้งหมดก่อนเริ่ม), `seats.ts`, `registrations.ts`, `waitlist.ts`, `waitlist-promote.ts`, `student-round.ts`, `clubs.ts`, `rounds.ts`, `routes/student.ts` และจาก `queue.ts` เฉพาะ `requireAdmittedTicket` กับ `liveTicket`
- **ทำ:** ทุก write transaction ในรอบเริ่มด้วย `pg_advisory_xact_lock(round_id)` ก่อนอ่านสิ่งที่ใช้ตัดสินผล (กฎข้อ 3), `UPDATE ... WHERE registered < capacity`, idempotency key และ `registration_events` (กฎข้อ 7), promote engine ที่ไม่ล็อกเองและต้องถูกเรียกใน transaction ที่ถือ lock ของรอบอยู่แล้ว, `adminChange` ในคำตอบของนักเรียน ทุก transaction ต้อง COMMIT หรือ ROLLBACK และคืน connection เสมอ
- **ประตูคิว (เปลี่ยนจากแผนเดิม):** ย้าย `requireAdmittedTicket` มาทำในขั้นนี้เลย เพราะเป็นแค่การอ่านธรรมดาในเส้นทางเขียนที่นั่ง (ไม่ถือ queue lock) ถ้ารอไว้ G4 Go จะปล่อยนักเรียนข้ามคิวในรอบที่มีคิวได้ ระหว่างนี้ ส่วน endpoint ของคิวเอง (join/heartbeat/done/GET และ `lockQueue` ของการเขียนคิว) ยังอยู่ใน G4 เทสต์ของ G3 สร้าง ticket ด้วย SQL แทน
- **เทสต์ที่ย้าย:** `student`, `student-registration`, `registration-concurrency` (500 request แย่งที่นั่งเดียว), `registration-change`, `waitlist`, `queue-gate` และ invariant check ทั้งหมด พร้อม helper `test/support/lock-waiter.ts`, `registration.ts`, `queue.ts` (ส่วนที่เทสต์เหล่านี้ใช้)
- **เสร็จเมื่อ:** concurrency test และ invariant check ผ่าน (ไม่เกิน capacity, ไม่ลงซ้ำ, `clubs.registered` ตรงกับจำนวนแถวจริง)

#### ผล G3

**ทำแล้ว (2026-12-14)** ไม่มี dependency ใหม่ (D6)

- **package:** `internal/roundlock` (advisory lock ทุกตัวและลำดับของมัน แทน `round-lock.ts` คอมเมนต์เรื่อง deadlock ยกมาครบ), `internal/seat` (ลง/ยกเลิก/เปลี่ยน/เข้า-ออก waitlist, promote engine, สิ่งที่นักเรียนอ่าน), `internal/queue` (มีแค่ประตูคิว `RequireAdmittedTicket` และ `LiveTicket`), `internal/jstime` (เวลาแบบ `toISOString()`), route ของนักเรียนใน `internal/httpapi/student.go` และ `internal/seattest` (fixture กับ invariant SQL ของเทสต์ ไม่นับ coverage เหมือน `pgtest`)
- **`roundlock.Held` เป็นหลักฐานว่าถือ lock อยู่:** มีแค่ `Round`, `RoundOfClub` และ `RoundsForImport` ที่สร้าง `Held` ได้ และ `seat.Promote` รับ `Held` ของรอบนั้น promote จึงไม่ล็อกเองและเรียกโดยไม่ถือ lock ไม่ได้ตั้งแต่ตอน compile (G5 และ G7 ได้ `Held` จากการล็อกของตัวเอง) key ของ lock ตรงกับ Node ทุกตัว (round = bigint, import = `(1, 1)`, คิว = `(2, round_id)`) มีเทสต์ว่าสาม key space ไม่ชนกัน และ `RoundsForImport` ล็อกรอบของภาคเรียนกับรอบที่ยังไม่ปิดของภาคเรียนอื่นเรียง id จากน้อยไปมาก
- **ประตูคิวไม่ import `seat`:** `seat.AdmissionGate` เป็น func type ส่วน `queue.RequireAdmittedTicket` คืน func ที่ signature เดียวกัน และ `httpapi` เป็นคนประกอบ เพราะการเขียนของคิวใน G4 ต้องใช้ `seat.SelectStudentRound` ถ้า `seat` import `queue` จะวนกัน
- **ตัวเลข id ใน body:** `clubId` อ่านเป็น `json.RawMessage` แล้วแปลงด้วย `strconv.ParseFloat` แบบ double ของ `JSON.parse` จึงรับ `1.0`, `1e0`, `1.0000000000000001` (เท่ากับ 1) และปฏิเสธ `1.5`, `-0`, `0`, `2147483648`, `1e400`, `"1"`, `null`, `true`, `[1]` ตรงกับ Zod ทุกตัว (อยู่ใน capture) key ที่หายไปหรือเป็น `null` ไม่ผ่าน
- **เวลา:** `jstime.Time` ตัด (ไม่ปัด) เป็นมิลลิวินาทีแบบที่ node-postgres อ่าน `timestamptz` เป็น `Date` (ลองทุก fraction 6 หลักแล้ว `1000 * parseFloat` ของ JS ไม่เพี้ยนสักค่า) และ `now` ของการเลือกรอบก็ตัดเป็นมิลลิวินาทีก่อนส่งเป็น `$2` และก่อนคิด status เหมือน `Date` ที่ Node ส่ง ขอบหน้าต่างจึงตัดสินเหมือนกัน
- **query ของ GET:** มี parameter เมื่อมีชิ้นที่ไม่ว่างระหว่าง `&` ตาม fast-querystring (`?`, `?&` ผ่าน แต่ `?=`, `?a` ได้ 400) guard มาก่อนเสมอ (admin ส่ง `?grade=1` ได้ 403 ไม่ใช่ 400)
- **`Options`:** `DB` เปลี่ยนเป็น `*db.Pool` (route ต้องเปิด transaction เอง จึงลบ interface `Database`) และเพิ่ม `Queue` (ค่าศูนย์ = `config.DefaultQueue`) ที่ `serve` ส่ง `cfg.Queue` ให้ การเขียนทั้งห้า route ใช้งบเดียวกัน 30 ครั้งต่อนาทีต่อนักเรียน (`ratelimit` ตัวเดิม) นับหลัง guard และ validate ส่วน log ใช้ key เดียวกับ pino (`studentId`, `roundId`, `clubId` เป็น `null` ได้, `fromClubId` เมื่อมี, `outcome`, `promoted`, `promotions`) และ `student ... refused` เฉพาะ error ธุรกิจ
- **เทสต์ที่ย้าย (ทีละเคส):** `student_test.go`, `student_registration_test.go`, `registration_change_test.go`, `waitlist_test.go`, `queue_gate_test.go`, `registration_concurrency_test.go` (21 เคสเท่าไฟล์ของ Node รวม 500 คนแย่ง 30 ที่นั่ง, 500 คนลงหรือเข้ารายชื่อรอ 970 request, ประตูคิวในการแข่ง, admin สลับคิวเปิด/ปิดระหว่างแข่ง, การเปลี่ยนชุมนุมแข่งกัน, promote 10 จาก 50 คน) ทุกเคสจบด้วย invariant 16 ข้อที่ยก SQL มาจาก `registration.ts` ทั้งชุด (และ invariant ของคิว 5 ข้อในไฟล์ที่ Node ตรวจ) ทุกตัวรันด้วย `-race`
- **ของที่ยังไม่มีในขั้นนี้ เทสต์ทำแทนด้วย SQL:** การเข้าคิว (`takeTurn`, `admitStudents`) เป็นการเขียน ticket admitted ใต้ `roundlock.Queue` จริง, การปล่อยคิว (done) การหมดอายุ และการย้อนเวลา ticket เป็น UPDATE ตรงๆ (ย้อนเวลาทำเป็นเจ้าของ DB แบบ Node), การแก้รอบของ admin เป็น import lock → round lock → UPDATE `max_active` → promote และการแก้จำนวนรับเป็น round lock ของชุมนุม → UPDATE → promote (ขั้นตอนเดียวกับ `updateRound`/`updateClub` ซึ่งมาใน G5) เทสต์ที่เรียก `promoteWaitlist` ตรงๆ ใน Node (ไม่ถือ lock) ฝั่ง Go ต้องล็อกรอบก่อนเพราะ `Held` ส่วนเคส "admin จัดนักเรียนที่ไม่มี ticket" ของ `queue-gate` รอ G6 `timing.ts` ไม่มีเทสต์ใน G3 ใช้ (G2 ย้ายแล้ว)
- **Go เพิ่ม:** เทสต์ของ `roundlock`, เทสต์ที่ทำให้ทีละ statement ของทุกการเขียนและการอ่านล้ม (นับ statement จากการรันจริงก่อน แล้วให้ statement ที่ n ล้มทีละตัว ต้องได้ error กลับทุกครั้งและข้อมูลไม่เปลี่ยน statement อื่นรันบน Postgres จริง), เทสต์ของ `jstime` และ HEAD/query ว่าง
- **วิธีเทียบ:** ยิง 199 request ไปที่ api ของ Node จริง (`NODE_ENV=production`, ต่อด้วย `club_app`, Postgres ชั่วคราว ข้อมูลสมมติชุด `studentParitySeed`) ครอบคลุมทุก error code ที่ route ของนักเรียนตอบได้, replay และ key ซ้ำ, รอบ upcoming/closed/ไม่มีรอบ, ประตูคิวในรอบที่มี `max_active`, `adminChange` ทั้งสี่แบบ, validation (field เกิน, key ผิดตัวพิมพ์, `1.0` ฯลฯ) และ rate limit แล้วจดลง `internal/httpapi/testdata/node-student-parity.json` `TestStudentRoutesAnswerAsNode` ยิงลำดับเดียวกันไปที่ Go บนฐานที่ seed เหมือนกัน ต้องได้ status, body (รวมลำดับ key), header ที่ route ตั้ง และการปิด connection ตรงกันทุกไบต์ เวลาที่ request เขียน (`registeredAt`, `joinedAt`, `at`) แทนด้วย `<time>` หลังตรวจว่ารูปแบบตรง `toISOString()` แล้ว ส่วน `connection: keep-alive` ที่ Node ใส่ตัดออกทั้งสองฝั่ง **เก็บ capture ใหม่:** วางไฟล์ `_test.go` ชั่วคราวใน `internal/httpapi` ที่เรียก `pgtest.StartMigrated` → `seedStudentParity` → `startNodeAPI` → `runStudentParity` แล้วเขียนผลเป็น JSON (key ตัวเล็ก ตัด `connection: keep-alive`) ทับ `testdata/node-student-parity.json` รันด้วย Node 24 ใน PATH แล้วลบไฟล์นั้น (ไม่ commit)
- **interop:** `TestSeatsAcrossTheNodeAndGoApis` รัน server ของ Node จริงคู่กับ Go บนฐานเดียวกัน: ที่นั่งที่ลงผ่าน Node อ่าน replay และยกเลิกผ่าน Go ได้ (และกลับกัน), รายชื่อรอที่เข้าผ่าน Go ถูก promote โดยการยกเลิกผ่าน Node, register ของ Node รอ round lock ที่ `roundlock.Round` ของ Go ถือ และ 300 คนแย่ง 30 ที่โดยแบ่งครึ่งไป Node ครึ่งไป Go ได้ 30 พอดี invariant ผ่าน (ข้ามเมื่อไม่มี Node 24 ยกเว้นใน CI เหมือน G2)
- **ตัวเลขจากเครื่อง dev (ไม่ใช่ load test):** 500 request ลงพร้อมกันได้ราว 0.7 วินาที และ 970 request ของ 500 คนที่ลงหรือเข้ารายชื่อรอราว 1.2 วินาที ทั้งคู่ใน `-race` pool 20 connection เทียบกับเครื่องจริงไม่ได้
- coverage รวม 94.9% ยกพื้นเป็น 94%

ต่างจาก Node โดยตั้งใจหรือเลี่ยงไม่ได้ (ยังไม่แก้ฝั่ง Node):

- request ที่ client ตัดไปกลาง transaction Go ยกเลิก query ที่ค้างและ rollback (`ctx` ของ request) Node ทำต่อจน commit ผลสุดท้ายถูกทั้งคู่: ส่งซ้ำด้วย key เดิมแล้ว Node ได้คำตอบ replay ส่วน Go ทำใหม่ตั้งแต่ต้น
- Node ใส่ header `Connection: keep-alive` ใน response ของ HTTP/1.1 ส่วน Go ไม่ใส่ (ค่าเริ่มต้นของ HTTP/1.1 เหมือนกัน) ต่อจากเรื่อง `Keep-Alive` ของ G1

### G4: คิว

- **สเปก:** `services/queue.ts`, `routes/student-queue.ts`, `packages/shared/src/queue.ts`, [คิวในวันลงทะเบียน](operations.md#คิวในวันลงทะเบียน) (ประตูคิว `requireAdmittedTicket` และ `403 queue_required` ทำแล้วใน G3: `internal/queue/gate.go`)
- **ทำ:** join/heartbeat/done/GET ถือ `roundlock.Queue` (`pg_advisory_xact_lock(2, round_id)`) ตัวเดียวและเขียนแค่ `queue_tickets`, ถ้า writer ใดถือทั้ง round lock และ queue lock ให้ถือ queue lock ทีหลังสุด, `409 queue_off` สำหรับรอบที่ไม่มีคิว (ค่า `QUEUE_IDLE_TIMEOUT_SECONDS` และ `QUEUE_ADMISSION_TTL_SECONDS` อ่านใน `config.Queue` แล้วตั้งแต่ G1)
- **เทสต์ที่ย้าย:** `queue`, `queue-concurrency` และ helper `test/support/queue.ts` ส่วนที่เหลือ แล้วเปลี่ยน `seattest.TakeTurn`/`AdmitDirectly`/`ReleaseTicket` และเคสของ `queue_gate_test.go` ที่ G3 เขียน ticket ด้วย SQL ให้ผ่าน endpoint ของคิวจริงแบบ Node

#### ผล G4

**ทำแล้ว (2026-12-14)** ไม่มี dependency ใหม่ (D6)

- **package:** `internal/queue` เพิ่มการเขียนของคิว `Join`, `Heartbeat`, `Release` (done) ที่รับ `db.Querier` ของ transaction ที่ route เปิด แบบเดียวกับ `seat` และการอ่าน `Read` (snapshot แบบ read-only) กับ `HasAdmittedTicket` SQL ทุก statement ยกมาจาก `queue.ts` ตรงตัว (การหมดอายุ, heartbeat, `INSERT` ที่ใช้ `clock_timestamp()`, การรับเข้าด้วย CTE กับ `= ANY (ARRAY(...))`, done และการอ่าน ticket ที่คิด `secondsLeft` ด้วยนาฬิกาของ DB) route อยู่ใน `internal/httpapi/student_queue.go`
- **ทิศของ import:** `queue` import `seat` (`FindStudentGrade`, `SelectStudentRound`, `Round`) เพื่อเลือกรอบแบบเดียวกับ `GET /api/student/round` ส่วน `seat` ไม่ import `queue` ตามที่ G3 เตรียมไว้ (ประตูคิวยังเป็น func ที่ `httpapi` ประกอบ) เทสต์ของ `queue` ที่ใช้ `seattest` จึงอยู่ใน package `queue_test`
- **lock (กฎข้อ 3):** join, heartbeat และ done ถือ `roundlock.Queue` ของรอบตัวเดียว เขียนแค่ `queue_tickets` และอ่านทุกอย่างที่ใช้ตัดสินการรับเข้า (การหมดอายุ, ticket ของตัวเอง, จำนวนที่รับแล้ว, `max_active` และหน้าต่างของรอบ) หลังได้ lock แล้ว ส่วนการเลือกรอบอยู่ก่อน lock เหมือน Node เพราะ id ของรอบคือ key ของ lock และ `queue_off` ตัดสินจากรอบที่เลือกไว้ก่อน lock เหมือน Node (การแก้รอบของ admin ไม่ถือ queue lock อยู่แล้ว ส่วนการรับเข้าอ่าน `max_active` อีกครั้งใน statement ของตัวเอง) Go เพิ่มเทสต์ว่าการเขียนทั้งสามรอ queue lock ของรอบนั้น ผ่านได้ทันทีขณะที่อีก transaction ถือ import lock กับ round lock ของรอบเดียวกัน และไม่รอ queue lock ของรอบอื่น
- **ticket ใน JSON:** `Ticket.MarshalJSON` เขียนเฉพาะ field ของ status นั้นตามลำดับ key ของ `queueTicketSchema` (`status, position` หรือ `status, admittedUntil, secondsLeft`) `admittedUntil` ใช้ `jstime` แบบ G3
- **rate limit:** สองงบแยกจากงบ 30 ครั้งของการเขียนที่นั่ง คือ 60 ครั้งต่อนาทีที่ GET (รวม HEAD) กับ heartbeat ใช้ร่วมกัน และ 20 ครั้งต่อนาทีที่ join กับ done ใช้ร่วมกัน นับหลัง guard และ validate (body เป็น `{}` แบบ strict ส่วน GET ห้ามมี query) log ใช้ key เดียวกับ pino (`studentId`, `roundId` ที่เป็น `null` ได้เมื่อ done แล้วไม่มีรอบ, `outcome`, `ticket`, `expired`, `admitted`) และ `student queue ... refused` มีแค่ `studentId` กับ `outcome` GET ไม่ log
- **เทสต์ที่ย้าย (ทีละเคส):** `queue_test.go` (ทุกเคสของ `queue.test.ts`) และ `queue_concurrency_test.go` (4 เคสของ `queue-concurrency.test.ts`: 500 คนกด join พร้อมกันได้ admitted 30 พอดีและที่เหลือ waiting ลำดับ 1–470, น้อยกว่า `max_active` ได้ทุกคน, done 10 คนแข่งกับ heartbeat 490 ตัวได้ช่องว่างตามลำดับคิว, คนเดียวกด join 20 ครั้งพร้อมกันได้ ticket เดียว) ทุกเคสจบด้วย invariant ของที่นั่ง 16 ข้อและของคิว 5 ข้อ (`seatEnv.lowered` แทน `{ lowered }` ของ Node) ทั้งหมดรันด้วย `-race` และมี connection แยกคอยอ่านจำนวน admitted ที่ commit แล้วตลอดการแข่ง (ต้องเห็นสูงสุดเท่ากับ 30 พอดี ไม่ใช่แค่ไม่เกิน) Go เพิ่มเทสต์ที่ทำให้ทีละ statement ของ join, heartbeat, done และการอ่านล้มแบบ G3 (`internal/queue/fault_test.go`) coverage ของ `internal/queue` และ `student_queue.go` 100%
- **helper ที่เปลี่ยนตาม Node:** `seattest.TakeTurn` เข้าคิวผ่าน `queue.Join` จริงแบบ `takeTurn` ของ Node (ไม่ยก `max_active` เองอีกแล้ว ticket ที่ยังรอทำให้เทสต์ล้ม) และรับค่าคิวของ app ทาง `TakeTurnFor` ด้วย เพราะ join จริงทำให้ ticket ที่เกินเวลาของทั้งรอบหมดอายุ (`admitStudents` ของ Node ยังไม่มีเทสต์ใน G4 ใช้ จึงรอขั้นที่ใช้) `queue_gate_test.go` สร้าง ticket ผ่าน endpoint join/done จริงและให้ ticket หมดอายุด้วย join ของนักเรียนอีกคนแบบ Node เคส "คืนคิวระหว่างลงทะเบียน" ของ `registration_concurrency_test.go` ใช้ done จริง แล้วลบ `ReleaseTicket`/`ExpireTicket` ที่ไม่มีใครใช้ ส่วน `AdmitDirectly` และ `RewindTickets` ยังเป็น SQL เหมือน `admitDirectly`/`rewindTickets` ของ Node และ `AddWaitingTicket` เหลือไว้ให้เทสต์ fault ของคิวจัดฉาก เคสอื่นของ G3 ผ่านโดยไม่ต้องแก้
- **วิธีเทียบ:** ยิง 213 request ไปที่ api ของ Node จริง (`NODE_ENV=production`, ต่อด้วย `club_app`, ค่าคิวเริ่มต้น, Postgres ชั่วคราว ข้อมูลสมมติชุด `queueParitySeed`) ครอบคลุม guard ทุกแบบ, join ครั้งแรก/ซ้ำ/หลังรอบปิด/รอบ upcoming/closed/ไม่มีรอบ, ลำดับ waiting, การรับเข้าเมื่อมีช่อง, heartbeat ที่ต่ออายุ, ticket ที่ idle เกินหรือเกิน TTL (seed ด้วย `INSERT` ที่ย้อนเวลาไว้แล้ว จึงไม่ต้องย้อนกลางทาง), done ทุกสถานะ, `queue_off`, `not_in_queue`, query และ body ที่ผิด (field เกิน, key ผิดตัวพิมพ์, `__proto__`, ไม่ใช่ object, JSON เสีย, ไม่มี body, `text/plain`, form, charset, BOM) และ rate limit ทั้งสองงบ แล้วจดลง `internal/httpapi/testdata/node-queue-parity.json` `TestQueueRoutesAnswerAsNode` ยิงลำดับเดียวกันไปที่ Go ต้องตรงกันทุกไบต์แบบ G3 `admittedUntil` แทนด้วย `<time>` หลังตรวจรูปแบบ `toISOString()` และ `secondsLeft` แทนด้วย `<seconds>` เมื่อเป็นจำนวนเต็มไม่เกิน TTL 600 **เก็บ capture ใหม่:** วางไฟล์ `_test.go` ชั่วคราวใน `internal/httpapi` ที่เรียก `pgtest.StartMigrated` → `seedQueueParity` → `startNodeAPI` → `runQueueParity` แล้วเขียนผลเป็น JSON แบบ G3 ทับไฟล์นั้น (แล้วรัน prettier) รันด้วย Node 24 ใน PATH แล้วลบไฟล์นั้น (ไม่ commit)
- **interop:** `TestQueueAcrossTheNodeAndGoApis` รัน server ของ Node จริงคู่กับ Go บนฐานเดียวกันด้วยค่าคิวเดียวกัน (idle 3600 วินาทีซึ่งเป็นค่าสูงสุดที่ Node รับ): ticket ที่รอซึ่งเข้าผ่าน Node อ่านจากทั้งสองฝั่งได้คำตอบเดียวกันทุกไบต์ และ ticket ที่ admitted ผ่าน Go อ่านจากทั้งสองฝั่งได้ `admittedUntil` ตรงกันถึงมิลลิวินาที (ซึ่งการเทียบกับ capture แทนด้วย `<time>`), done ผ่าน Node แล้ว heartbeat ผ่าน Go ได้ช่องที่ว่าง, การรับเข้าที่ Go ทำเปิดประตูคิวให้ register ผ่าน Node, join ของ Node รอ `roundlock.Queue` ที่ Go ถือ และ 300 คนกด join พร้อมกันแบ่งครึ่งไป Node ครึ่งไป Go ได้ admitted 30 พอดี (ตัวอ่านเห็นสูงสุด 30) ที่เหลือ waiting ลำดับ 1–270 invariant ผ่าน (ข้ามเมื่อไม่มี Node 24 ยกเว้นใน CI เหมือน G2/G3)
- **ตัวเลขจากเครื่อง dev (ไม่ใช่ load test):** 500 join พร้อมกันราว 0.8 วินาทีใน `-race` pool 20 connection ตัวอ่านแยกอ่านจำนวน admitted ได้ราว 4,000 ครั้งระหว่างนั้น เทียบกับเครื่องจริงไม่ได้
- coverage รวม 95.3% ยกพื้นเป็น 95%

ต่างจาก Node: ไม่มีเรื่องใหม่ในขั้นนี้ (213 แบบตรงกันทุกไบต์) นอกจากเรื่องเดิมของ G3 ที่ใช้กับ route ของคิวด้วย คือ request ที่ client ตัดไปกลาง transaction Go ยกเลิกและ rollback (ส่งใหม่ได้ผลเดียวกันเพราะการเขียนของคิว idempotent อยู่แล้ว) และ Go ไม่ใส่ header `Connection: keep-alive`

### G5: admin จัดการรอบและชุมนุม

- **สเปก:** `routes/admin-rounds.ts`, `routes/admin-clubs.ts`, `services/rounds.ts`, `services/clubs.ts`, `http/audit-log.ts`
- **ทำ:** การแก้รอบถือ import lock (`lockImport`) ก่อนแล้วจึง `lockRound` แล้ว promote ทุกครั้ง, การแก้จำนวนรับ promote ต่อ, `logAdminChange` หลัง commit, `409 capacity_below_registered`, `round_exists`, `round_not_empty`, `round_students_moved`
- **เทสต์ที่ย้าย:** `admin-rounds`, `admin-clubs`, `admin-promote`

#### ผล G5

**ทำแล้ว (2026-12-15)** ไม่มี dependency ใหม่ (D6)

- **package:** `internal/round` (`rounds.ts`: `List`, `Find`, `Create`, `CreateBatch`, `Update`, `Delete`) และ `internal/club` (`clubs.ts`: `ListOfRound` ใน snapshot แบบ read-only และ `Update`) รับ `db.Querier` แบบ `seat`/`queue` ส่วน route อยู่ใน `internal/httpapi/admin_rounds.go`, `admin_clubs.go` การอ่าน input ตาม schema ของ shared อยู่ใน `admin_input.go` และ `logAdminChange` อยู่ใน `audit.go` (G6 เพิ่ม action ของตัวเองที่นั่น) `club` import `round` และ `round` import `seat`, `queue`, `roundlock` ไม่มีทางกลับ `jsNumber` (`Number(string)`) ย้ายจาก `config` ไปเป็น `internal/jsnumber` เพราะ id ใน path ใช้ด้วย และ `queue.Seconds` (เดิม `seconds`) export ให้ `round` ใช้คำนิยาม ticket ที่ยังนับของคิว (`queue.LiveTicket`) ตัวเดียวกันกับค่าคิวของ app
- **SQL ยกมาจาก `rounds.ts`/`clubs.ts` ตรงตัว:** `selectWithTotals` (CROSS JOIN LATERAL สามก้อน), INSERT ... RETURNING ใน CTE, batch ด้วย `unnest($5::smallint[])` ของ GRADES, `assertNoMovedStudents`, DELETE ที่ FK violation ใดก็ได้เป็น `round_not_empty`, 23505 บน `rounds_term_grade_key` เป็น `round_exists`, CHECK `rounds_check` เป็น validation_error ข้อความ `closesAt must be after opensAt` และ CHECK อื่นเป็น validation_error เปล่า, `clubs_check` เป็น `capacity_below_registered` 404 ของ service ใช้ข้อความ `Round not found`/`Club not found` แบบ Node ไม่มี SELECT ตรวจก่อนเขียน คำสั่งที่ถูกปฏิเสธจึงกิน id ของ sequence เท่ากันทั้งสองฝั่ง
- **lock (กฎข้อ 3):** การแก้รอบ `roundlock.Import` → `roundlock.Round` → UPDATE → `assertNoMovedStudents` → `seat.Promote` ด้วย `Held` ของ `Round` → อ่านรอบใหม่ การแก้ชุมนุม `roundlock.RoundOfClub` (ไม่มีชุมนุม = 404) → UPDATE → promote เฉพาะเมื่อส่ง capacity → อ่านชุมนุมใหม่ ตรวจแล้วว่าสร้าง สร้างทั้งภาคเรียน และลบ ไม่ถือ advisory lock ใน Node จึงคงไว้แบบนั้น (รอบใหม่ไม่มีชุมนุม รอบที่ลบได้ก็ไม่มี และการลบล็อกแค่แถวของมันแถวเดียว) promote ไม่ล็อกเองเหมือนเดิม
- **เวลาในหน้าต่างรอบ:** regex ของ `z.iso.datetime({ offset: true })` ของ Zod 4.6.7 ยกมาทั้งตัว (วันที่จริงรวมปีอธิกสุรทิน, ต้องมีวินาที, ทศนิยมกี่หลักก็ได้, `Z` หรือ `±HH:MM`, `T`/`Z` ตัวใหญ่เท่านั้น) แล้วคิดมิลลิวินาทีแบบ `Date.parse` ของ V8 (เอาทศนิยมสามหลักแรก ตัด ไม่ปัด) ใช้ตรวจปี ค.ศ. 2000–2099 ตามเวลาไทยและ `closesAfterOpens` ส่วนค่าที่ส่งให้ Postgres คือข้อความเดิมของ request (pgx ส่ง string เป็น text) Postgres จึงอ่านถึงไมโครวินาทีและปัดเองเหมือนที่ได้จาก Node บรรทัด log ของ batch เขียน `new Date(opensAt).toISOString()` จากมิลลิวินาทีชุดเดียวกัน status ของรอบคิดจากนาฬิกาของ app (`Options.Now` ตัดเป็นมิลลิวินาทีแบบ G3) เหมือน `new Date()` ของ Node
- **ข้อความและตัวเลข:** ความยาวนับเป็น code point ไม่ใช่ UTF-16 unit (Zod 4.6.7 `codePointLength` ตรงกับที่ G2 พบ capture ยืนยัน: ภาคเรียน emoji 32 ตัวผ่าน 33 ตัวไม่ผ่าน, ชื่อชุมนุม emoji 200 ตัวผ่าน) trim แบบ JavaScript (`jsstring`), `\p{Cc}` ห้ามทุกตัวยกเว้น `\t\n\r` ในรายละเอียด ตัวเลขใน body อ่านแบบ `JSON.parse` (double): `1.0`, `1e0` ผ่าน, capacity `-0` และ `1e-400` คือ 0 และผ่าน, grade/maxActive `-0` ไม่ผ่าน PATCH ใช้ `Optional[json.RawMessage]` แยก ไม่ส่ง/`null`/ค่า (`maxActive: null` ปิดคิว ส่วน `null` ของ field อื่นถูกปฏิเสธ) id ใน path ใช้ `z.coerce.number()` คือ `Number(text)`: `01`, `1.0`, `1e0`, `%201`, `0x1`, `0b1`, `0o1`, `+1`, `1.`, `.1e1`, `%091%0A` เป็น 1 ทั้งหมด ส่วน `""`, `%20`, `0x`, `1_0`, `NaN`, `-0`, `Infinity`, `2147483648` เป็น 400 query `?term=` เป็น `z.object` ธรรมดา (key ที่ไม่รู้จักถูกทิ้ง) อ่านแบบ fast-querystring (`+` เป็นช่องว่าง, `%` ที่ decode เป็น UTF-8 ไม่ได้คงข้อความเดิม, `term` ซ้ำเป็น array จึง 400, `?term` ไม่มี `=` คือ `""` จึง 400)
- **router:** find-my-way ให้ parameter รับ segment ว่าง (และ `.`/`..`) ตามที่เป็น: `PATCH /api/admin/rounds/` และ `GET /api/admin/rounds//clubs` คือ route นั้นที่ id เป็น `""` ได้ 400 ไม่ใช่ 404 ส่วน ServeMux ให้ wildcard แค่ segment ที่ไม่ว่างและ redirect path ที่ไม่สะอาด `router.ServeHTTP` จึงส่ง path ที่ไม่สะอาดให้ ServeMux โดยแทน segment ว่าง/`.`/`..` ด้วย NUL ซึ่งไม่มี segment คงที่ตัวไหนตรงและไม่มี id ไหนผ่าน (ได้ 400 เท่ากับ `""`) ส่วน path ที่ segment นั้นเป็นส่วนคงที่ (`/api//health`, `/api/admin//rounds`) ยังเป็น 404 เหมือน G1 เคสเดิมของ G1 ผ่านทั้งหมด
- **audit log:** `logAdminChange` เขียน `admin change` ด้วย `audit`, `adminId` แล้ว details ตามลำดับของแต่ละ route ใน TS (`roundId, term, grade, opensAt, closesAt, maxActive` / `term, roundIds, opensAt, closesAt, maxActive` / `roundId, changed, opensAt, closesAt, maxActive, promoted[, promotedStudentIds]` / `roundId` / `clubId, roundId, changed, capacity, promoted[, promotedStudentIds]`) `changed` คือ field ที่ส่งเรียงตัวอักษร `maxActive` ที่เป็น null เขียนเป็น `null` และ `promotedStudentIds` มีเฉพาะเมื่อ promote มากกว่า 0 เขียนหลัง commit เท่านั้น ไม่มีข้อความของชุมนุม ชื่อครู หรือชื่อนักเรียน
- **เทสต์ที่ย้าย (ทีละเคส):** `admin_rounds_test.go` 55 เคสเท่าไฟล์ของ Node (รวม `roundStatusAt` 4 เคสที่ทดสอบ `seat.StatusAt`) เพิ่มอีก 1 เคสว่า `changed` เรียงตามตัวอักษรไม่ว่า body ส่ง key ลำดับใด, `admin_clubs_test.go` 39 เคสเท่า Node (สองไฟล์นี้ตั้ง `registered` ตรงๆ แบบ Node จึงไม่ตรวจ invariant หลังเคสเหมือน Node ยกเว้นการแข่งสร้างรอบซ้ำ 8 request ที่ตรวจ invariant ท้ายเคส ส่วนสองเคสที่การแก้ชุมนุมรอ lock ของการลงทะเบียนที่ค้างอยู่ตรวจไม่ได้เพราะ fixture ของ Node ตั้ง `registered` เอง) และ `admin_promote_test.go` 23 เคสจาก 29 ของ Node ทุกเคสจบด้วย invariant 16 ข้อ รวมสองการแข่ง (แก้จำนวนรับขณะยกเลิก/ลง/เข้ารายชื่อรอ และเปิดรอบซ้ำขณะลงทะเบียน) ใต้ `-race` เคสที่ใช้ import แค่ในฐานะผู้ถือ lock ("waits for an import commit that is running", "makes an import commit wait behind an edit… without deadlock") จำลองลำดับ lock ของ import ใน transaction ของเทสต์ด้วย `roundlock.Import` + `roundlock.RoundsForImport` (ใน without deadlock ใช้ภาคเรียนของรอบนั้นจริง จึงต้องได้ FOR SHARE และ round lock ของรอบนั้นหลังการแก้ commit) และตรวจ statement ที่รออยู่ด้วยข้อความ SQL ของ Go (`SELECT pg_advisory_xact_lock($1::int, $2::int)`)
- **รอ G7 (ยืนยันการ promote ของ import เอง):** 5 เคสใต้ `POST /api/admin/import/commit` ("promotes in queue order when the file raises a capacity in an open round", "logs how many it promoted, per round, as counts only", "promotes nobody in a round that is closed", "promotes in every open round of the term whose capacity it raised", "promotes nobody when the file is refused") และ "promotes in queue order when an import commit raises the capacity" ของรอบที่ถูกย้ายกลับเป็น upcoming
- **ของแทนจาก G3 ที่เปลี่ยน:** `setMaxActiveAsAdmin` และ `setCapacityAsAdmin` ใน `registration_concurrency_test.go` เรียก `round.Update`/`club.Update` จริงใน transaction ของตัวเอง แบบที่ไฟล์ Node เรียก `updateRound`/`updateClub` ส่วนที่ Node ใช้ SQL ตรงเองคงไว้: `UPDATE clubs SET capacity` ใน `waitlist_test.go`, `seattest.SetMaxActive`, `seat/fault_test.go` และเคส "takes no lock but the queue's" ของ `queue_concurrency_test.go` (เทสต์ของ Go เองที่ถือ lock ของการแก้รอบโดยไม่แก้อะไร)
- **Go เพิ่ม:** เทสต์ที่ทำให้ทีละ statement ของ `round.List`/`Find`/`Create`/`CreateBatch`/`Update` (เปิดรอบซ้ำที่ promote สองคน)/`Delete` และ `club.ListOfRound`/`Update` (ทั้งที่ promote และไม่ promote) ล้ม ด้วย `seattest.FailEveryStatement` (helper ร่วมตัวใหม่ แบบเดียวกับของ G3/G4) เทสต์ error ธุรกิจของ service ตรงๆ และใน `auth_parity_test.go` เปิด 5 เคส `admin route …` ที่ G2 ข้ามไว้รอ G5 (เทียบกับ capture เดิมผ่านทั้งหมด)
- **วิธีเทียบ:** ยิง 330 request ไปที่ api ของ Node จริง (`NODE_ENV=production`, ต่อด้วย `club_app`, ค่าคิวเริ่มต้น, Postgres ชั่วคราว ข้อมูลสมมติชุด `adminParitySeed`) ครอบคลุม guard ทุกแบบ (ไม่มี session, นักเรียน, ต้องเปลี่ยนรหัสทั้ง admin และนักเรียน, HEAD, ก่อน validate params/query/body แต่หลัง parse body), error code ทุกตัวที่ route ตอบได้, replay ของการสร้าง (`round_exists`) และการลบ (404), 204 ของการลบ (ไม่มี content-type และ content-length เหมือน Go), เวลาทุกรูปแบบข้างต้นและขอบปี, ตัวเลขทุกรูปแบบใน body และ path, ความยาวและการ normalize ข้อความ (emoji, NBSP, BOM, U+2028, NEL, lone surrogate, NUL), field เกิน, key ผิดตัวพิมพ์, `__proto__`, `constructor`, ไม่ใช่ object, JSON เสีย, ไม่มี body, `text/plain`, form, charset, BOM, path ว่าง/`.`/`..` และการ promote ของการแก้รอบและชุมนุม แล้วจดลง `internal/httpapi/testdata/node-admin-parity.json` `TestAdminRoundAndClubRoutesAnswerAsNode` ยิงลำดับเดียวกันไปที่ Go ต้องตรงกันทุกไบต์ ไม่มีค่าใดต้องแทนด้วย `<time>` (หน้าต่างของรอบมาจาก request และ seed) และนาฬิกาของ app ในเทสต์หยุดที่วันที่เก็บ capture (`adminParityCapturedAt`) status ของรอบปี 2030–2032 ใน capture จึงยังเป็น upcoming ไม่ว่าเทสต์จะรันปีไหน (session ลงชื่อด้วยนาฬิกาจริงและไม่มี `nbf` จึงยังใช้ได้) **เก็บ capture ใหม่:** วางไฟล์ `_test.go` ชั่วคราวใน `internal/httpapi` ที่เรียก `pgtest.StartMigrated` → `seedAdminParity` → `startNodeAPI` → `runAdminParity` แล้วเขียนผลเป็น JSON แบบ G3/G4 (key ตัวเล็ก) ทับไฟล์นั้น รันด้วย Node 24 ใน PATH แล้วลบไฟล์นั้น (ไม่ commit) และรัน prettier
- **interop:** `TestAdminWritesAcrossTheNodeAndGoApis` รัน server ของ Node จริงคู่กับ Go บนฐานเดียวกัน: รอบที่สร้างผ่านฝั่งหนึ่งถูกแก้ ลบ และชน `round_exists` ผ่านอีกฝั่ง (ทั้งสองทิศ) รายการรอบและรายชื่อชุมนุมอ่านได้ตรงกันทุกไบต์, จำนวนรับที่เพิ่มผ่าน Node promote คนที่เข้ารายชื่อรอผ่าน Go และกลับกัน, การเปิดรอบซ้ำผ่าน Go promote คนที่เข้าผ่าน Node และกลับกัน, การแก้รอบของ Node รอ import lock และ round lock ที่ Go ถือ และการแก้ชุมนุมของ Node รอ round lock ที่ Go ถือ, และทางกลับ: การแก้รอบของ Go รอ import lock ที่การแก้รอบของ Node ถือ (Node ค้างที่ row lock ของแถวรอบ) และการแก้ชุมนุมของ Go รอ round lock ที่การแก้ชุมนุมของ Node ถือ invariant ผ่านทุกเคส (ข้ามเมื่อไม่มี Node 24 ยกเว้นใน CI เหมือน G2–G4)
- coverage รวม 95.8% (พื้นยังเป็น 95%)

ต่างจาก Node: ไม่มีเรื่องใหม่ในขั้นนี้ (330 แบบตรงกันทุกไบต์) นอกจากเรื่องเดิมของ G3 (request ที่ client ตัดกลาง transaction Go rollback และไม่ใส่ `Connection: keep-alive`) พฤติกรรมของ Node ที่จดไว้ (ยังไม่แก้ตามหลักการข้อ 1):

- Zod ตรวจปีของหน้าต่างด้วยมิลลิวินาทีที่ตัดแล้ว แต่ Postgres ปัดไมโครวินาที: `closesAt` `2099-12-31T16:59:59.9999999Z` ผ่าน (ตัดเป็น `.999`) แต่เก็บเป็น `2099-12-31T17:00:00.000Z` คือ 2100-01-01 เวลาไทยพอดี ซึ่งเป็นขอบที่ schema ไม่ยอม และ `09:00:00.9999999Z` เก็บเป็น `09:00:01.000Z` ผลเสียไม่มี (ต่างไม่ถึงมิลลิวินาที)
- `closesAfterOpens` เทียบเป็นมิลลิวินาที CHECK ของ DB เทียบไมโครวินาที PATCH ที่ส่งปลายเดียวจึงได้ `closesAt must be after opensAt` จาก DB ได้แม้ต่างกันไม่ถึงมิลลิวินาที (ตั้งใจ แต่ข้อความต่างจาก 400 เปล่าของ schema)
- id ใน path รับ `0x1`, `0b1`, `0o1`, `%091%0A` เป็น 1 เพราะ `z.coerce.number()` คือ `Number()` ไม่ใช่การอ่านเลขฐานสิบ

### G6: admin แก้แทนนักเรียนและประวัติ

- **สเปก:** `services/club-members.ts`, `club-waitlist.ts`, `event-log.ts`, `round-students.ts`, `routes/admin-club-members.ts`, `routes/admin-events.ts`
- **เทสต์ที่ย้าย:** `admin-members`, `admin-waitlist`, `admin-events`, `student-admin-change`

### G7: import และรหัสผ่าน

- **สเปก:** `import/` ทั้งโฟลเดอร์, `services/import-plan.ts`, `import-commit.ts`, `initial-passwords.ts`, `password-reset.ts`, `classroom-order.ts`, `routes/admin-import.ts`, `routes/admin-students.ts`, `export/initial-passwords-workbook.ts`, `generate-template.ts`, `dev/` (sample import), [docs/excel.md](excel.md)
- **ทำ:** ยืนยัน import ล็อกทุกรอบที่เกี่ยวข้องด้วย `lockRoundsForImport` เรียง id จากน้อยไปมากต่อจาก import lock และต้องได้ lock ครบก่อนแตะแถวใด, promote ทีละรอบที่ล็อกไว้, การออกรหัสเริ่มต้นและรีเซ็ตรหัสถือ import lock ก่อน row lock, ขีดจำกัดขนาดไฟล์และ zip, `assertSameOrigin` ใน route อัปโหลด, normalize ผ่าน golden vectors, subcommand `generate-template` และ `generate-sample-import` (ไม่อยู่ใน image production เหมือนเดิม)
- **เทสต์ที่ย้าย:** `admin-import`, `admin-import-commit`, `import-commit-round-locks`, `import-template`, `xlsx-file`, `sample-import`, `sample-import-commit`, `admin-initial-passwords`, `initial-passwords-import-lock`, `admin-password-reset` และ 6 เคสของ `admin-promote` ที่ G5 เลื่อนไว้ (การ promote ของการยืนยัน import เอง ดู [ผล G5](#ผล-g5)) ใส่ใน `admin_promote_test.go`
- **ทำเพิ่ม:** แปลงเคสใน `packages/shared/test/` เป็น golden vectors (ทำก่อนขั้นนี้ได้ในวันที่สะดวก)
- **จาก G0:**
  - guard ต้องแตก stream เองด้วย `f.OpenRaw()` + `compress/flate` แบบมีเพดาน เหมือน `xlsx-file.ts` ถ้าใช้ `f.Open()` ธรรมดา `archive/zip` จะหยุด stream ที่ยาวเกินขนาดที่ประกาศด้วย `ErrFormat` ก่อน zip bomb ที่ปลอมขนาดจึงได้ `invalid_workbook` แทน `file_too_large`
  - เปิดไฟล์ด้วย `UnzipSizeLimit` = `UnzipXMLSizeLimit` = เพดานของ import (30 MB) ค่าเริ่มต้นของ excelize เขียน worksheet ที่ใหญ่กว่า 16 MB ลงไฟล์ชั่วคราว ซึ่งชนกับ `read_only` ใน compose
  - zip โครงสร้างแปลก (จำนวน entry ไม่ตรง, มีช่องว่างก่อน directory, disk number) Node ปฏิเสธที่ guard ส่วน Go ปฏิเสธที่ excelize ได้ code เดียวกัน ถ้าต้องการให้ปฏิเสธที่ขั้นเดียวกันให้ port การตรวจของ `readCentralDirectory` มาด้วย
  - excelize ไม่ยอมรับชื่อชีตที่มี `[ ]` ต้อง port ตัวทำชื่อชีตของ `sheet.ts`

### G8: export Excel/PDF

- **สเปก:** `export/` ทั้งโฟลเดอร์, `services/name-lists.ts`, `routes/admin-export.ts`, [Export รายชื่อ](excel.md#export-รายชื่อ)
- **ทำ:** `escapeCellText` ที่เดียว (กฎข้อ 8), รายห้องมีนักเรียนทุกคนรวมคนที่ยังไม่ลง, เลขหน้านับใหม่ต่อชุมนุม/ห้อง, ฟอนต์ Sarabun และ `OFL.txt` ฝังใน binary ด้วย `embed`, `409 export_outdated`, `404 nothing_to_export`
- **เทสต์ที่ย้าย:** `admin-export`, `escape-cell` และตัวอ่าน PDF สำหรับเทสต์ (writer ของเราใช้รูปแบบเดียวกับ pdfkit ตัวอ่านใน `test/support/pdf.ts` จึง port ตรงได้)
- **จาก G0:**
  - PDF ใช้ `go-text/typesetting` + writer ของเราเอง และ subset ฟอนต์พร้อมใส่ tag ชื่อฟอนต์ (`XXXXXX+Sarabun-…`) ซึ่งเป็นแบบที่ภาพตรงกับ pdfkit ทุก pixel (ฝังทั้งฟอนต์ไฟล์ราว 105 KB ส่วน subset ราว 30 KB ขณะที่ pdfkit 26 KB)
  - ตัวจัดรูปวันที่ พ.ศ. เวลาไทยใน footer ต้องเขียนเอง เพราะ Go ไม่มี ICU แบบ `Intl.DateTimeFormat`
  - เพิ่มเทสต์ชื่อยาวหลายแบบสำหรับการตัดตาม grapheme (`uniseg` แทน `Intl.Segmenter`) และเทสต์ว่า shape ทั้งบรรทัด (Go) ได้ความกว้างเท่ากับ shape ทีละคำ (pdfkit) ใน spike มีชื่อที่ต้องตัดแค่ชื่อเดียว
  - เทสต์ฝั่ง Go ต้องอ่านไฟล์ export ด้วย excelize เพราะ exceljs อ่าน `docProps/core.xml` ที่ excelize เขียนไม่ได้ (exceljs เข้มเรื่อง prefix `cp:` ส่วนไฟล์ถูกต้องตามมาตรฐาน)

### G9: cutover

1. tag `node-api-final` ที่ commit ล่าสุดก่อนลบ
2. `e2e/global-setup.ts`: เลิก import `hashPassword` จาก `apps/api/src` (ใช้ hash ที่สร้างจาก Go หรือ subcommand ของ binary) และเลิกเรียก `tsx` เปลี่ยนเป็น `club-api migrate` กับ `club-api serve` แล้วรัน `pnpm e2e` ให้ผ่านครบทุกไฟล์
3. `Dockerfile`: ลบ stage `build-api` ของ Node, image `api` เป็น binary บน distroless nonroot และ HEALTHCHECK เรียก `club-api healthcheck` (distroless ไม่มี shell/curl)
4. `compose.prod.yml`: service `migrate` เรียก `club-api migrate` และ `api` เรียก `club-api serve`
5. แก้ `scripts/smoke-images.sh` (uid ของ nonroot ใน distroless คือ 65532 ไม่ใช่ uid ของ `node`, คำสั่ง `node dist/...`), `smoke-compose.sh`, `smoke-backup.sh` แล้วรันทั้งสามตัว
6. ลบ `apps/api` (Node) แล้วย้าย `apps/api-go` เป็น `apps/api` (ตาม D2) ลบ dependency ของ Node api ออกจาก lockfile
7. อัปเดตเอกสารตาม checklist ด้านล่าง
8. รัน `scripts/check-no-data-files.sh`, `pnpm format:check`, `pnpm typecheck`, `pnpm lint`, `pnpm test:coverage`, `pnpm build`, `pnpm e2e` และ smoke ทั้งสามตัว ให้ผ่านทั้งหมด

## การ deploy หลังย้าย

ภาพรวมเหมือนเดิม: Docker Compose บน EC2 เครื่องเดียว image 2 ตัว ลำดับ postgres → migrate → api → web

- image `api` เหลือ binary เดียวบน distroless (ประเมินว่าราว 10–20 MB ยังไม่ได้วัด) build บนเครื่อง t4g ได้ arm64 อยู่แล้ว หรือ build จากเครื่องอื่นด้วย `GOARCH=arm64`
- คำสั่งบนเครื่องจริงเปลี่ยนจาก `node dist/create-admin.js <login_id>` เป็น `dcp run --rm --no-deps api create-admin <login_id>`
- ไฟล์ migration และฟอนต์ฝังใน binary ด้วย `embed` ไม่ต้อง copy ไปกับ `dist/`
- hardening (`cap_drop`, `no-new-privileges`, `read_only`) ใช้ได้เหมือนเดิม
- O4 runbook เขียนตามแบบ Go ได้เลย เพราะทำหลังแผนนี้

## Checklist เอกสารตอน G9

- **README:** Tech Stack (Runtime, Backend, Validation, Database, Migration, Auth, PDF, Test, Deploy), โครงสร้างโปรเจกต์, Testing, จุดเด่นทางเทคนิคที่อ้างถึง Node
- **CLAUDE.md:** สถานะ, ตาราง Tech Stack, Commands (dev, create-admin, seed-dev, generate-template, generate-sample-import, migrate), กฎที่อ้าง path ของ TS (`round-lock.ts`, `audit-log.ts`, `escape-cell.ts`, `session.ts`, `same-origin.ts`, `db-role.test.ts`), Code style (ลบ `apps/api` ออกจากขอบเขตของส่วน TypeScript และเปลี่ยน `apps/api-go/` ในส่วน Go เป็น `apps/api/` ตาม D2), เครื่องมือคุณภาพโค้ด, CI
- **docs/security.md:** argon2 ที่ใช้, rate limit, database role, header
- **docs/operations.md:** image (O1), compose (O2), env (`APP_ENV` ตาม D4), คำสั่ง create-admin, dependency audit (`govulncheck`)
- **docs/excel.md:** library ที่ใช้อ่าน/เขียน Excel และสร้าง PDF
- **`deploy/production.env.example`:** ชื่อ env ที่เปลี่ยน
- เอกสารนี้: เปลี่ยนสถานะเป็นเสร็จ หรือย้ายเนื้อหาที่ยังใช้ไปไว้ที่อื่นแล้วลบ

## ความเสี่ยง

| ความเสี่ยง | ผลกระทบ | ทางรับมือ |
|---|---|---|
| PDF ภาษาไทยใน Go วางสระ/วรรณยุกต์ไม่ถูก | รายชื่อที่พิมพ์ให้ครูอ่านไม่ได้ | **ปิดแล้ว:** G0 ผ่านด้วย `go-text/typesetting` + writer เอง เหลือความเสี่ยงที่ writer เป็นโค้ดของเราเอง จึงต้องมีเทสต์เทียบกับข้อความและความกว้างที่คาดไว้ใน G8 |
| Go รับ request ที่ Zod ปฏิเสธ (field เกิน, key ผิดตัวพิมพ์, PATCH สามสถานะ) | กฎข้อ 5 รั่วโดยไม่มีเทสต์ไหนล้ม | `DisallowUnknownFields` ทุก request และเทสต์ของทั้งสามเรื่องใน G1 |
| กฎ normalize สองชุด (Zod กับ Go) ไม่ตรงกัน | import ได้ข้อมูลต่างจากที่หน้าเว็บตรวจ | golden vectors ที่ทั้งสองฝั่งรัน |
| ลำดับ lock ผิดตอนเขียนใหม่ | deadlock หรือรับเกินจำนวน | port concurrency test และ lock-waiter test ทุกตัว อ่าน `round-lock.ts` ก่อนเขียน G3 |
| เขียนเทสต์ใหม่พร้อมโค้ดใหม่แล้วพลาดซ้ำจุดเดียวกัน | bug ที่เคยแก้แล้วกลับมา | ย้ายเทสต์จากไฟล์เดิมทีละเคส ไม่เขียนจากความเข้าใจ ตรวจว่าทุก commit `fix(...)` มีเทสต์ฝั่ง Go |
| ใช้เวลานานกว่าที่คิด ทั้งที่มีวันลงทะเบียนจริงกำหนดแล้ว | ไม่ทันวันจริง | tag `node-api-final` deploy ได้ทันทีเพราะงานโค้ดของ Node ครบแล้ว |
