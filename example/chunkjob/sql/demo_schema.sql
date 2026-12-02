-- Business tables for the chunk-job sample.
-- The framework metadata tables (BATCH_*) are created from sql/schema_mysql.sql.
-- These two tables hold the data the demo chunk step reads and writes, plus a
-- unique key on the output so a duplicated chunk would fail loudly instead of
-- silently processing the same item twice.

CREATE TABLE IF NOT EXISTS demo_source_item
(
    ITEM_ID      BIGINT       NOT NULL PRIMARY KEY,
    ITEM_CODE    VARCHAR(40)  NOT NULL,
    ITEM_PAYLOAD VARCHAR(200) NOT NULL,
    FILTER_FLAG  TINYINT      NOT NULL DEFAULT 0
) ENGINE = InnoDB;

CREATE TABLE IF NOT EXISTS demo_processed_item
(
    ITEM_ID     BIGINT      NOT NULL PRIMARY KEY,
    ITEM_CODE   VARCHAR(40) NOT NULL,
    PROCESSED_BY VARCHAR(100) NOT NULL,
    PROCESS_TIME DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
) ENGINE = InnoDB;
