-- Нужен, только если таблица candles уже создана старой версией программы.
-- Выполнить один раз, предварительно сделав резервную копию базы.
-- Старые строки хранят тикер, новые хранят uid. Скрипт переводит старые на uid.
BEGIN;

-- Если свеча уже загружена заново под uid, старая копия с тикером не нужна.
DELETE FROM candles old
USING instruments i, candles new
WHERE old.instrument_id = i.ticker AND i.class_code = 'TQBR'
  AND new.instrument_id = i.uid AND new.ts = old.ts;

UPDATE candles c SET instrument_id = i.uid
FROM instruments i
WHERE c.instrument_id = i.ticker AND i.class_code = 'TQBR';

ALTER TABLE candles
	ALTER COLUMN open TYPE NUMERIC(18, 9),
	ALTER COLUMN high TYPE NUMERIC(18, 9),
	ALTER COLUMN low TYPE NUMERIC(18, 9),
	ALTER COLUMN close TYPE NUMERIC(18, 9),
	ADD CONSTRAINT candles_instrument_fk FOREIGN KEY (instrument_id) REFERENCES instruments(uid);

COMMIT;
