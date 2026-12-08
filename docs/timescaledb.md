# TimescaleDB 検証メモ

telemetry_events の集計を TimescaleDB で速くできるかを、手元で試した記録。
**まだ本番には入れていない。** 入れるときの判断材料と手順の下書きを兼ねる。

検証日: 2026-11-27 / TimescaleDB 2.32.1 + Toolkit 1.28.0 (`timescale/timescaledb-ha:pg18`)

---

## 結論

- **効くのは継続集計 (continuous aggregate)。** 決まった形の集計 (ホーム、サービス、ルート、メトリクスの推移) が 5〜8 倍速くなる。p95 は近似になり、誤差は約 1%。
- **圧縮はサイズに効く。速さにはほぼ効かない。** 圧縮したチャンクは 1/10 になった (5.5GB → 548MB)。集計の速さはほぼ同じで、索引に頼る問い合わせは逆に遅くなる。
- **hypertable にするだけでは速くならない。** 期間で絞る問い合わせは、もともと時刻の索引で絞れていた。
- 入れるなら、順番は「hypertable + 圧縮 + 保持期間」でデータ量を抑え、そのあと「よく見る集計を継続集計に寄せる」。
- 2026-11 時点の本番は、`a3f7d40` の修正 (索引の追加、ORDER BY の修正、JIT 停止) で問題ない速さになった。急ぐ必要はなく、データ量が増えて 7 日表示などが遅くなってきたら進める。

## 測った条件

- データ: 14 日分、2,177 万行 (メトリクス 1,450 万、スパン 580 万、ログ 145 万)、3 サービス × 4 インスタンス。
- 本番に合わせ、`shared_buffers=32MB`、`max_connections=20`、`jit=off` にした (yunirun の DB 既定値)。
- 素の PostgreSQL 18 には、`a3f7d40` 時点のスキーマと索引を入れた。
- 各問い合わせを 3 回実行した中央値。WSL2 上の docker なので、OS のページキャッシュは温まっている。

## 結果 (ms)

| # | 問い合わせ | 素の PG | hypertable | + 圧縮 | 継続集計 |
|---|---|---:|---:|---:|---:|
| Q1 | ホーム: サービスごとの件数・失敗・p95 (7 日) | 586 | 502 | 723 | **72** |
| Q2 | 同上 (1 時間) | 5 | 5 | 5 | 5 |
| Q3 | サービスごと 1 時間ごとの p95 (7 日) | 528 | 456 | 425 | **127** |
| Q4 | 1 サービスのルート一覧 (7 日) | 235 | 224 | 175 | **40** |
| Q5 | 探索: メトリクスの新しい 100 行 (7 日) | 4 | 5 | 68 | — |
| Q6 | 探索: メトリクスの件数の推移 (7 日) | 248 | 615 | 289 | **87** |
| Q7 | 1 メトリクスの平均の推移 (7 日) | 90 | 97 | 122 | **59** |
| Q8 | 属性 (`user`) ごとのリクエスト数 (1 日) | 96 | 103 | 102 | — |
| Q9 | 属性 (`http.route`) で絞った推移 (7 日) | 391 | 142 | 338 | — |
| Q10 | メトリクス名の一覧 | 2 | 11 | **15,618** | 82 |
| Q11 | ログの本文検索 (1 日) | 19 | 22 | 21 | — |
| Q12 | トレース ID で引く | 2 | 5 | 28 | — |

「—」は継続集計で賄えない (生の行を読むしかない) もの。

サイズ:

| | 大きさ |
|---|---:|
| 素の PG (表 + 索引) | 5.5 GB |
| hypertable | 6.1 GB |
| + 13 日分を圧縮 | 1.2 GB |
| 継続集計 `requests_1m` | 155 MB (72 万行) |
| 継続集計 `events_1m` | 448 MB (266 万行) |

p95 の精度 (7 日、サービスごと): 正確な値 284.96〜285.07 に対し、近似 (`percentile_agg` = UddSketch) は 288.15 だった。誤差は約 1.1%。

## 試した定義

```sql
-- 主キーに分割列 (at) を含める必要がある。
PRIMARY KEY (source,batch_id,ordinal,at)
-- 既定の at DESC 索引は作らない (events_kind_time などで足りるうえ、pgschema が消そうとする)。
SELECT create_hypertable('telemetry_events', by_range('at', interval '1 day'), create_default_indexes => false);

ALTER TABLE telemetry_events SET (
  timescaledb.compress,
  timescaledb.compress_segmentby = 'kind,source',
  timescaledb.compress_orderby = 'at DESC');

CREATE MATERIALIZED VIEW requests_1m WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT time_bucket('1 minute', at) AS bucket, source, name, revision,
  count(*) AS requests, count(*) FILTER (WHERE failed) AS errors,
  percentile_agg(value) AS latency           -- Toolkit。読むときは approx_percentile(0.95, rollup(latency))
FROM telemetry_events WHERE kind = 'span' AND entry
GROUP BY 1, 2, 3, 4 WITH NO DATA;

CREATE MATERIALIZED VIEW events_1m WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT time_bucket('1 minute', at) AS bucket, kind, source, name,
  count(*) AS rows, sum(value) AS total, count(value) AS valued, min(value) AS low, max(value) AS high
FROM telemetry_events GROUP BY 1, 2, 3, 4 WITH NO DATA;
```

`materialized_only = false` にすると、まだ集計されていない直近の分は生の行から補われる (real-time aggregation)。

## わかったこと・注意点

### 圧縮

- 圧縮したチャンクでは、行の索引 (events_metric_name など) が効かない。索引で数件を拾う問い合わせが遅くなる。
  - Q10 (メトリクス名の一覧) は 2ms から 15.6 秒になった。名前の一覧は、`events_1m` から引く (82ms) か、名前の表を別に持つ必要がある。
  - Q5、Q12 も数 ms から数十 ms になったが、こちらは問題ない範囲。
- 属性 (`attrs` の JSON) で絞る・まとめる問い合わせ (Q8、Q9) は、圧縮しても遅くならなかった。
- 13 チャンク (5.5GB) の圧縮に 29 秒。本番ではポリシー (`add_compression_policy`) で少しずつ進める。
- 圧縮済みチャンクへの遅れた書き込みは動く (1,000 行で 110ms)。エージェントが溜めた古いデータを後から送ってきても困らない。
- `batch_id`、`ordinal` を segmentby / orderby に入れるよう警告が出る (主キーに入っているため)。今回は無視したが、主キーで 1 行を引く経路はないので問題はない。

### 継続集計

- 効果が大きいのは「長い期間 × 決まった形」。1 時間程度なら、生の行でも数 ms で済む。
- 任意の属性でまとめる・絞る問い合わせ (パネルの自由な集計、探索の行一覧、本文検索、トレース) は賄えない。**集計のコンパイラで「継続集計で答えられる形か」を判定して読み先を切り替える**仕組みが要る。導入の手間はここが一番大きい。
- 最初の集計作成に `requests_1m` で 21 秒、`events_1m` で 31 秒かかった。本番ではポリシー (`add_continuous_aggregate_policy`) で更新する。
- p95 は近似になる。正確さが要る画面 (モニターの閾値判定など) で使うかは別に決める。

### pgschema との相性

- 継続集計は、pgschema からは知らない view に見える。そのままだと **`DROP VIEW ... CASCADE` を出してデプロイのたびに消される。**
  - 作業ディレクトリに `.pgschemaignore` (`[views] patterns = ["*_1m"]`) を置くと対象から外れ、「差分なし」になった。
- `create_hypertable` が既定で作る `telemetry_events_at_idx` も、消す差分として出る。`create_default_indexes => false` で避ける。
- `create_hypertable`、圧縮設定、ポリシー、継続集計は pgschema の宣言に書けない。`bin/migrate.sh` の後段で、何度実行しても同じ結果になる psql として流す。

### 保持期間と削除

- いまの保持の仕組み (`telemetry_batches` を消すと `ON DELETE CASCADE` で行も消える) は、圧縮チャンクに対しても動いた (5,400 行のバッチ 1 件で 160ms)。
  - ただし 1 回 1,000 バッチずつ消す今の作りだと重い。本来は `drop_chunks` / `add_retention_policy` でチャンクごと捨てたい。
  - バッチ (`received_at`) と行 (`at`) で基準の時刻が違うので、両者の保持をどう揃えるかを決める必要がある。
- いまの本番は `TELEMETRY_RETENTION_DAYS` が未設定 (無期限) で、データが増え続ける。TimescaleDB を入れるかどうかに関係なく、保持期間は決めたほうがよい。

### 本番環境 (yunirun) 側

- DB のイメージは、yunirun の `dbImage` で全アプリ共通 (`postgres:18-alpine`)。yuniview だけ `timescale/timescaledb-ha:pg18` にする設定を yunirun に足す必要がある。
- `shared_preload_libraries` に `timescaledb` を足す必要がある。いまは `pg_stat_statements` だけ。
- Toolkit (`percentile_agg` など) は `-ha` イメージにだけ入っている。`timescale/timescaledb` イメージには入っていない。
- 既存の表を hypertable に変えるには、`create_hypertable(..., migrate_data => true)` で表を書き直す。その間は書き込みが止まる。止めたくなければ、新しい hypertable を作って期間ごとにコピーし、最後に入れ替える。
- 圧縮と継続集計は Timescale License (TSL) の機能。自分のサービスで使う分には問題ない。Apache 版だけのビルドやマネージド PostgreSQL では使えない。

## 拡張を使わない代わりの手

### 標準のパーティション (pgschema と相性が悪い)

PostgreSQL 標準の `PARTITION BY RANGE (at)` も試したが、pgschema との相性は TimescaleDB より悪かった。

- 実行時に作った日ごとのパーティション (`events_20261126` など) を、pgschema は宣言にない表とみなし、**`DROP TABLE ... CASCADE` でデータごと消そうとする。**
- `.pgschemaignore` の `[tables]` で除外しても、親表の主キーを毎回 `DROP CONSTRAINT` / `ADD CONSTRAINT` する差分が残った。デプロイのたびに全パーティションの主キー索引を作り直すことになる。

### 自前の集計表 (pgschema と相性がよい)

ワーカー (`index-pending`) がバッチを取り込むときに、1 分ごとの集計表へ足し込む。集計表は普通の表なので pgschema でそのまま宣言でき、拡張も yunirun の変更も要らない。

- 足し込み (`INSERT ... ON CONFLICT DO UPDATE SET requests = requests + EXCLUDED.requests`) にすれば、遅れて届いたデータも自然に入る。
- p95 は、値を対数の幅で区切った件数の配列 (ヒストグラム) として持てば、期間をまたいで足し合わせて近似できる。
- 圧縮はない。生の行は短く (例: 30 日) 持って消し、集計表は長く持つ、という分け方で量を抑える。

## 入れるときの手順 (案)

1. yunirun: アプリごとに DB イメージと `shared_preload_libraries` を指定できるようにする。
2. yuniview: `.pgschemaignore` と、hypertable・圧縮・継続集計を作る冪等な SQL を `bin/migrate.sh` に足す。主キーに `at` を足す。
3. 既存データの移行 (`migrate_data` か、コピーして入れ替え)。
4. 保持: `drop_chunks` を基準にし、バッチ側の削除と揃える。
5. 集計のコンパイラ: 継続集計で答えられる形のときだけ `requests_1m` / `events_1m` を読む。メトリクス名の一覧は `events_1m` から引く。
6. 本番の `pg_stat_statements` で、前後の所要時間を比べる。
