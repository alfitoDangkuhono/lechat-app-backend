# Lechat Backend

REST API backend untuk autentikasi dan profil pengguna, dibuat dengan Go, Gin, GORM, dan PostgreSQL.

## Persyaratan

- Go 1.26 atau lebih baru
- PostgreSQL

## Konfigurasi

Buat file `.env` di root project. Contoh:

```env
APP_PORT=8989

DATABASE_HOST=127.0.0.1
DATABASE_PORT=5432
DATABASE_USER=postgres
DATABASE_PASSWORD=your-password
DATABASE_NAME=lechat
SSL_MODE=disable

JWT_SECRET_KEY=replace-with-a-long-random-secret
ISSUER_SECRET_JWT=lechat-backend
EXPIRE_TOKEN=40
EXPIRE_REFRESH_TOKEN=24
EXPIRE_REFRESH_TOKEN_LINKED=336

CORS_ALLOW_ORIGINS=http://localhost:5173
CORS_ALLOW_METHODS=GET,POST,PUT,DELETE
CORS_ALLOW_HEADERS=Origin,Content-Type,Accept,Authorization,X-Link-Token
CORS_EXPOSE_HEADERS=Content-Length,Retry-After
CORS_ALLOW_CREDENTIALS=true
CORS_MAX_AGE=12h

S3_ENDPOINT_URL=http://127.0.0.1:9003
S3_REGION=us-east-1
S3_ACCESS_KEY_ID=replace-with-access-key
S3_SECRET_ACCESS_KEY=replace-with-secret-key
S3_BUCKET=lechat

OTEL_SERVICE_NAME=lechat-backend
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
DB_SLOW_QUERY_THRESHOLD=200ms
HTTP_SLOW_REQUEST_THRESHOLD=1s
```

`EXPIRE_TOKEN` adalah masa berlaku access token dalam detik, sedangkan `EXPIRE_REFRESH_TOKEN` dalam jam. `EXPIRE_REFRESH_TOKEN_LINKED` adalah masa berlaku refresh token sesi web tertaut (login QR), dalam jam (default `336` = 14 hari). Atur secret JWT yang unik dan kuat di environment; jangan gunakan default untuk deployment.

## OpenTelemetry

Aplikasi mengirim traces dan metrics menggunakan OTLP over HTTP. Jalankan OpenTelemetry Collector atau backend yang menerima OTLP pada endpoint yang dikonfigurasi. `OTEL_EXPORTER_OTLP_ENDPOINT` default ke `http://localhost:4318`; `OTEL_SERVICE_NAME` default ke `lechat-backend`. Ikuti format OTLP HTTP exporter untuk konfigurasi autentikasi/headers bila diperlukan. Jika Collector tidak tersedia, telemetry tidak akan tersimpan dan exporter dapat mencatat error.

Instrumentasi mencakup trace request HTTP dan frame WebSocket, query dan transaksi database (tersambung ke request lewat `context`), metrik HTTP, database, connection pool, realtime/panggilan, serta runtime Go. Setiap response membawa header `X-Trace-Id`, dan access log mencatat `trace_id` per request. Span database memuat SQL berparameter (`$1`, `$2`, …); nilai parameter tidak pernah ikut ke span, metrik, maupun log, termasuk untuk `db.Raw(...).Scan(...)` (lihat `database.NewSQLLogger`).

`DB_SLOW_QUERY_THRESHOLD` (default `200ms`) dan `HTTP_SLOW_REQUEST_THRESHOLD` (default `1s`) mengatur ambang query/request lambat. Setel sebagai durasi Go, misalnya `500ms` atau `1s`. Long-poll `GET /api/v1/device-links/:link_id/status?wait=…` sengaja ditahan sampai 25 detik, jadi tidak pernah ditandai lambat dan tidak masuk histogram latency (access log memberi `long_poll=true`). Setel `OTEL_SDK_DISABLED=true` untuk menjalankan aplikasi tanpa collector.

Sebuah job latar berjalan tiap menit (`services.CleanupJob`). Job ini menandai device link yang kedaluwarsa sebagai `expired` sambil menghapus bundle-nya, menghapus link yang sudah selesai setelah 24 jam, dan menghapus `token_revocations` yang tokennya sudah kedaluwarsa. Job hanya mencatat jumlah baris, dan aman dijalankan bersamaan di beberapa instance.

Katalog metric, struktur trace, format log, contoh query, dan aturan untuk developer (meneruskan `context`, transaksi, error internal) ada di [docs/OBSERVABILITY.md](./docs/OBSERVABILITY.md).

Foto profil menggunakan presigned URL S3/MinIO. `S3_ENDPOINT_URL` harus berupa endpoint HTTP/HTTPS; konfigurasi default menggunakan path-style untuk layanan S3-compatible lokal. Simpan bucket sebagai private dan atur CORS bucket agar origin frontend dapat melakukan `PUT`/`GET` dengan header `Content-Type`. Ikuti kontrak dan urutan upload di [docs/API.md](./docs/API.md) dan contoh React di [docs/REACT_INTEGRATION.md](./docs/REACT_INTEGRATION.md).

## Database

Jalankan migrasi SQL pada database PostgreSQL sebelum memulai aplikasi, dengan urutan:

1. `internal/database/migrations/20261027022509_create_users_table.up.sql`
2. `internal/database/migrations/20261029110000_create_token_revocations_table.up.sql`
3. `internal/database/migrations/20261103035647_conversations.up.sql`
4. `internal/database/migrations/20261103042002_conversations_members.up.sql`
5. `internal/database/migrations/20261103060346_messages.up.sql`
6. `internal/database/migrations/20261103061534_messages_receipts.up.sql`
7. `internal/database/migrations/20261103061749_user_devices.up.sql`
8. `internal/database/migrations/20261103070000_chat_hardening.up.sql`
9. `internal/database/migrations/20261103133900_contacts.up.sql`
10. `internal/database/migrations/20261103140000_group_invitations.up.sql`
11. `internal/database/migrations/20261104130000_message_replies.up.sql`
12. `internal/database/migrations/20261105023729_add_column_about_users_table.up.sql`
13. `internal/database/migrations/20261117023338_add_column_attribute_e2ee_table_message.up.sql`
14. `internal/database/migrations/20261117032025_add_column_public_keys_table_users.up.sql`
15. `internal/database/migrations/20261119000000_e2ee_direct_contract_iter1.up.sql`
16. `internal/database/migrations/20261120000000_backfill_public_key_updated_at.up.sql`
17. `internal/database/migrations/20261123000000_e2ee_group_contract_iter2.up.sql`
18. `internal/database/migrations/20261203100000_user_sessions.up.sql`
19. `internal/database/migrations/20261203100100_device_links.up.sql`

Migrasi `20261103070000_chat_hardening` menambah constraint pasangan pengguna direct. Setiap percakapan `direct` harus dibuat dengan `direct_user_low` dan `direct_user_high` berisi ID pengguna terurut (nilai rendah terlebih dahulu); keduanya harus menjadi anggota percakapan. Migrasi `20261103133900_contacts` menambah pertemanan dan mensyaratkan kontak berstatus `accepted` untuk chat direct. Percakapan direct lama yang tidak memiliki relasi kontak accepted tidak tampil/dapat digunakan sampai kedua pengguna berteman. Untuk pengiriman ulang yang idempotent, klien perlu mengirim `client_message_id` yang sama pada retry. Lampiran menyimpan `storage_key` dan metadata di database; isi file tetap perlu disimpan di object storage.

Migrasi `20261104130000_message_replies` menambahkan kolom nullable `messages.reply_to_message_id`. Untuk pesan balasan, nilai tersebut disimpan pada **baris pesan balasan** dan menunjuk ke ID pesan asal; baris pesan asal tidak diubah. Jalankan migrasi setelah deploy kode backend:

```powershell
migrate -path internal/database/migrations -database "postgres://<user>:<password>@<host>:<port>/<database>/<nama database>?sslmode=disable" up
```

Pastikan versi migrasi database sudah mencakup `20261104130000` dan kolom tersedia:

```sql
SELECT version, dirty FROM schema_migrations;

SELECT column_name
FROM information_schema.columns
WHERE table_schema = current_schema()
  AND table_name = 'messages'
  AND column_name = 'reply_to_message_id';
```

Untuk memeriksa pesan balasan yang sudah tersimpan:

```sql
SELECT id, conversation_id, sender_id, reply_to_message_id, body
FROM messages
WHERE reply_to_message_id IS NOT NULL
ORDER BY created_at DESC
LIMIT 20;
```

Aplikasi belum menjalankan migrasi database secara otomatis. Perintah `migrate ... up` menerapkan migrasi yang belum dijalankan sesuai urutan versinya; jangan hanya menjalankan ulang file SQL secara manual pada database yang sudah memakai migration tracking.

Comman membuat migration baru: `migrate create -ext sql -dir internal/database/migrations [nama_migration]`.

### Chat API

Dokumentasi API lengkap (payload, query, respons, error, dan event WebSocket) tersedia di [docs/API.md](./docs/API.md). Panduan integrasi frontend React ada di [docs/REACT_INTEGRATION.md](./docs/REACT_INTEGRATION.md).

Semua endpoint chat dan kontak membutuhkan access token pada header `Authorization: Bearer <token>`.

- `GET /api/v1/contacts` mengambil daftar teman yang sudah menerima permintaan pertemanan.
- `GET /api/v1/contacts/requests` mengambil permintaan masuk dan keluar; field `direction` menunjukkan arahnya.
- `POST /api/v1/contacts/requests` dengan body `{"phone":"..."}` mencari pengguna melalui nomor telepon dan mengirim permintaan. Jika kedua pengguna saling mengirim permintaan, hubungan langsung diterima.
- `POST /api/v1/contacts/:user_id/accept` menerima permintaan dari pengguna tersebut.
- `DELETE /api/v1/contacts/:user_id/requests` menolak permintaan masuk dari pengguna tersebut.
- `DELETE /api/v1/contacts/:user_id` menghapus pertemanan yang sudah diterima.

- `PUT /api/v1/keys/me` mengunggah atau merotasi public identity key P-256 milik pengguna sendiri.
- `GET /api/v1/users/:user_id/key` mengambil public identity key milik pengguna lain berdasarkan user ID numerik.

- `POST /api/v1/conversations` membuat percakapan. Body berisi `type` (`direct` atau `group`), `member_ids` (ID pengguna selain pembuat; minimal satu), dan `title` opsional untuk grup. Direct yang sama akan menggunakan percakapan yang sudah ada.
- `GET /api/v1/conversations` mengambil daftar percakapan beserta pesan terakhir dan jumlah pesan belum dibaca.
- `POST /api/v1/conversations/:conversation_id/keys` mengunggah dan mendistribusikan wrapped group key (AES-256 epoch key) untuk setiap anggota aktif grup.
- `GET /api/v1/conversations/:conversation_id/keys/me?key_version={key_version}` mengambil wrapped group key milik pengguna terautentikasi (default epoch terbaru).
- `POST /api/v1/conversations/:conversation_id/messages` mengirim pesan (direct wajib terenkripsi; grup mendukung format terenkripsi dengan `encryption_version: 1`, `key_version: <int>`, `ciphertext`, dan `iv`, serta pesan legacy plaintext).
- `POST /api/v1/conversations/:conversation_id/messages/ack` mengonfirmasi penerimaan dan penyimpanan ciphertext secara lokal di klien.
- `GET /api/v1/conversations/:conversation_id/messages?limit=50&before_id=<uuid>` mengambil pesan terbaru. Nilai `next_before_id` pada respons dapat dipakai untuk mengambil halaman berikutnya.
- `POST /api/v1/conversations/:conversation_id/delivered` dengan body `{"through_message_id":"<uuid>"}` mencatat pesan sampai cursor sebagai terkirim ke pengguna ini.
- `POST /api/v1/conversations/:conversation_id/read` dengan body `{"through_message_id":"<uuid>"}` menandai pesan sampai cursor sebagai dibaca.
- `PATCH /api/v1/messages/:message_id` dengan body `{"body":"teks baru"}` mengedit pesan milik pengguna.
- `DELETE /api/v1/messages/:message_id` menghapus pesan milik pengguna secara soft-delete.
- `POST /api/v1/conversations/:conversation_id/invitations` dengan body `{"user_id":123}` mengundang teman ke grup; hanya owner/admin grup yang dapat mengundang.
- `GET /api/v1/group-invitations` mengambil undangan grup yang menunggu respons.
- `POST /api/v1/group-invitations/:invitation_id/accept` menerima undangan dan menambahkan pengguna ke grup.
- `DELETE /api/v1/group-invitations/:invitation_id` menolak undangan.
- `DELETE /api/v1/conversations/:conversation_id/members/:member_id` mengeluarkan anggota. Anggota dapat keluar sendiri; admin/owner dapat mengeluarkan anggota sesuai rolenya. Owner belum dapat keluar karena transfer kepemilikan belum tersedia.

Percakapan direct hanya dapat dibuat dan digunakan selama kedua pengguna berteman; percakapan grup tetap dapat melibatkan pengguna yang bukan kontak. Implementasi ini menyediakan alur REST dan broadcast realtime melalui WebSocket; upload object storage belum diimplementasikan.

### WebSocket Realtime

Hubungkan klien ke `ws://<host>/api/v1/ws` (atau `wss://` di deployment TLS). Klien yang dapat mengirim header dapat memakai `Authorization: Bearer <access-token>`. Browser dapat mengirim frame pertama `{"type":"auth","token":"<access-token>"}` setelah koneksi terbuka. Token diperiksa saat koneksi dan secara berkala; koneksi ditutup saat token kedaluwarsa atau dicabut. Origin browser dibatasi oleh `CORS_ALLOW_ORIGINS`.

Frame JSON yang didukung:

- `conversation.join` dengan `conversation_id` untuk bergabung sekaligus mengambil histori terbaru; gunakan `limit` (maksimal 100) dan `before_id` untuk pagination.
- `conversation.history` mengambil halaman histori tanpa bergabung.
- `conversation.leave` meninggalkan room.
- `message.send` dengan `conversation_id`, `client_message_id`, `message_type: "text"`, dan `body`.
- `receipt.delivered` atau `receipt.read` dengan `conversation_id` dan `through_message_id`.
- `message.edit` dengan `message_id` dan `body`; `message.delete` dengan `message_id`.

Server mengirim event `auth.ok`, `conversation.history`, `message.created`, `message.updated`, `message.deleted`, `receipt.delivered`, `receipt.read`, dan `error`. Hanya anggota aktif yang bergabung ke room menerima broadcast. WebSocket dan REST memakai service yang sama untuk validasi akses dan penyimpanan pesan.

## Menjalankan aplikasi

Dari root project:

```powershell
go mod download
go run .
```

Server berjalan pada port `APP_PORT` (default `8989`). Endpoint health check tersedia di `GET /health`.

### Docker Compose

`docker-compose.yml` menjalankan PostgreSQL, migrasi (`golang-migrate`), RustFS (object storage S3-compatible) beserta pembuatan bucket, dan API:

```powershell
copy .env.example .env   # isi DATABASE_PASSWORD, JWT_SECRET_KEY, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY
docker compose up -d --build
```

- API: `http://localhost:8989`, RustFS S3 API: `http://localhost:9003`, RustFS console: `http://localhost:9001`.
- Host database, endpoint S3, dan endpoint OTLP otomatis diarahkan ke container; nilai lain dibaca dari `.env`.
- `S3_ACCESS_KEY_ID` dan `S3_SECRET_ACCESS_KEY` sekaligus menjadi kredensial admin RustFS (default `rustfsadmin` bila kosong). Jika `DATABASE_PASSWORD` berisi karakter khusus URL, encode dulu karena dipakai di URL migrasi.
- Untuk tes avatar dari HP di LAN, setel `DOCKER_S3_PUBLIC_ENDPOINT_URL=http://<IP-LAN>:9003`.
- Observability (Grafana + OTLP di `http://localhost:3000`): set `DOCKER_OTEL_SDK_DISABLED=false` lalu `docker compose --profile observability up -d`.
- Migrasi baru dijalankan otomatis setiap `docker compose up`. Hapus semua data: `docker compose down -v`.

## API

Semua endpoint API menggunakan prefix `/api/v1`.

### Register

`POST /api/v1/registers`

Body:

```json
{
  "username": "jane",
  "email": "jane@example.com",
  "password": "secret1",
  "phone": "08123456789"
}
```

Jika berhasil, respons memuat `token` (access token) dan `refresh_token`.

### Login

`POST /api/v1/sessions`

Body:

```json
{
  "email": "jane@example.com",
  "password": "secret1"
}
```

Respons sukses memuat `token` (access token) dan `refresh_token`.

### Refresh sesi

`POST /api/v1/sessions/refresh`

Gunakan **refresh token** dari register/login pada header `Authorization`. Jangan mengirim access token untuk endpoint ini.

```http
Authorization: Bearer <refresh_token>
```

Jika valid, API mengembalikan pasangan token baru dan mencabut refresh token yang digunakan. Refresh token hanya dapat dipakai sekali.

### Check session

`GET /api/v1/sessions/check-session`

Memeriksa apakah sesi masih aktif. Membutuhkan access token:

```http
Authorization: Bearer <token>
```

### Profile

`GET /api/v1/profile`

Mengambil profil pengguna yang identitasnya berasal dari access token. Membutuhkan header `Authorization: Bearer <token>`.

### Logout

`DELETE /api/v1/sessions`

Mencabut access token yang digunakan untuk request. Membutuhkan header `Authorization: Bearer <token>`. Access token yang sudah dicabut tidak dapat dipakai lagi pada endpoint terproteksi. Refresh token diterbitkan terpisah; logout saat ini tidak mencabut refresh token tersebut.

Endpoint refresh dan endpoint dalam group `authenticated` memvalidasi signature, masa berlaku, tipe token, dan status pencabutan token. API mengembalikan `401 Unauthorized` jika token hilang atau tidak valid.

## Logging

Log aplikasi dan GORM ditulis ke folder `logs/` dalam file harian (`log-YY-MM-DD.log`). GORM mencatat error SQL dan query lambat lebih dari 200 ms. Parameter query disamarkan pada log GORM. Pesan `SLOW SQL` menandakan query melewati ambang waktu tersebut; itu tidak selalu berarti query gagal. Periksa status HTTP dan error GORM untuk mengetahui hasilnya.

## Menjalankan test

Jalankan semua unit test:

```powershell
go test ./...
```

Test endpoint autentikasi berada di `unit_test/autentication_test.go`.