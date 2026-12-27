package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"math/big"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"github.com/KakoeToImya/exit_test/exit"
	"github.com/KakoeToImya/exit_test/trade"
	"github.com/Invest-SDK/invest-go/investgo"
	pb "github.com/Invest-SDK/invest-go/proto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"go.uber.org/zap"
)

const (
	classCode    = "TQBR"
	candleWindow = 3 * time.Hour // для 5-секундных свечей API отдаёт не больше 200 минут за запрос
	minCashRub   = 10_000        // если на счёте песочницы меньше, пополняем
	payInRub     = 100_000
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS instruments (
	uid TEXT PRIMARY KEY,
	ticker TEXT NOT NULL,
	class_code TEXT NOT NULL,
	name TEXT,
	UNIQUE(ticker, class_code)
);
CREATE TABLE IF NOT EXISTS candles (
	id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	instrument_id TEXT NOT NULL REFERENCES instruments(uid),
	ts TIMESTAMPTZ NOT NULL,
	open NUMERIC(18, 9),
	high NUMERIC(18, 9),
	low NUMERIC(18, 9),
	close NUMERIC(18, 9),
	volume BIGINT,
	UNIQUE(instrument_id, ts)
);
ALTER TABLE candles ADD COLUMN IF NOT EXISTS volume BIGINT;`

func main() {
	period := flag.Duration("period", time.Hour, "за какой период загружать свечи, например 24h")
	trade := flag.Bool("trade", false, "вместо загрузки свечей открыть сделку в песочнице")
	ticker := flag.String("ticker", "SBER", "тикер для сделки")
	sideName := flag.String("side", "long", "направление сделки: long или short")
	lots := flag.Int64("lots", 1, "количество лотов")
	flag.Parse()

	// Вся работа в run, чтобы при ошибке успели выполниться defer.
	if err := run(*period, *trade, *ticker, *sideName, *lots); err != nil {
		log.Fatalf("Ошибка: %v", err)
	}
}

func run(period time.Duration, trade bool, ticker, sideName string, lots int64) error {
	if period <= 0 {
		return errors.New("period должен быть больше нуля")
	}
	side, err := parseSide(sideName)
	if err != nil {
		return err
	}
	// Файла .env может не быть, если переменные заданы в окружении.
	if err := godotenv.Load(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("чтение .env: %w", err)
	}
	token := os.Getenv("TBANK_TOKEN")
	if token == "" {
		return errors.New("не задан TBANK_TOKEN")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	logger, err := zap.NewDevelopment()
	if err != nil {
		return fmt.Errorf("создание логгера: %w", err)
	}
	defer logger.Sync()

	// Повторы при сбоях сети и превышении лимита SDK делает сам.
	client, err := investgo.NewClient(ctx, investgo.Config{
		Token:         token,
		EndPoint:      "sandbox-invest-public-api.tbank.ru:443",
		AppName:       "testdataloader",
		TLSCACertFile: "tbank-ca.pem",
	}, logger.Sugar())
	if err != nil {
		return fmt.Errorf("создание клиента: %w", err)
	}
	defer func() {
		if err := client.Stop(); err != nil {
			logger.Error("Ошибка при закрытии клиента", zap.Error(err))
		}
	}()

	if trade {
		return runTrade(ctx, client, logger, ticker, side, lots)
	}
	return loadCandles(ctx, client, logger, period)
}

func parseSide(s string) (Side, error) {
	switch strings.ToLower(s) {
	case "long":
		return Long, nil
	case "short":
		return Short, nil
	}
	return 0, fmt.Errorf("side должен быть long или short, сейчас %q", s)
}

// loadCandles загружает свечи по всем тикерам. Сбой одного окна не прерывает
// остальные, но в конце возвращается ошибка со списком пропусков.
func loadCandles(ctx context.Context, client *investgo.Client, logger *zap.Logger, period time.Duration) error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("не задан DATABASE_URL")
	}
	tickers, err := loadTickersFromFile("ticker.csv")
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("подключение к базе: %w", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("создание таблиц: %w", err)
	}

	instruments := client.NewInstrumentsServiceClient()
	market := client.NewMarketDataServiceClient()
	end := time.Now().UTC()
	var failed []error

	for _, ticker := range tickers {
		if ctx.Err() != nil {
			return errors.Join(append(failed, ctx.Err())...)
		}
		uid, err := saveInstrument(ctx, pool, instruments, ticker)
		if err != nil {
			logger.Error("Инструмент пропущен", zap.String("ticker", ticker), zap.Error(err))
			failed = append(failed, fmt.Errorf("%s: %w", ticker, err))
			continue
		}
		for from := end.Add(-period); from.Before(end); from = from.Add(candleWindow) {
			to := from.Add(candleWindow)
			if to.After(end) {
				to = end
			}
			saved, err := loadWindow(ctx, pool, market, uid, from, to)
			if ctx.Err() != nil {
				return errors.Join(append(failed, ctx.Err())...)
			}
			if err != nil {
				logger.Error("Окно не загружено", zap.String("ticker", ticker),
					zap.Time("from", from), zap.Time("to", to), zap.Error(err))
				failed = append(failed, fmt.Errorf("%s %s - %s: %w", ticker,
					from.Format(time.RFC3339), to.Format(time.RFC3339), err))
			} else {
				logger.Info("Окно загружено", zap.String("ticker", ticker), zap.Int("saved", saved),
					zap.Time("from", from), zap.Time("to", to))
			}
			if err := sleep(ctx, 100*time.Millisecond); err != nil {
				return errors.Join(append(failed, err)...)
			}
		}
	}
	return errors.Join(failed...)
}

func saveInstrument(ctx context.Context, pool *pgxpool.Pool,
	instruments *investgo.InstrumentsServiceClient, ticker string) (string, error) {

	resp, err := instruments.InstrumentByTicker(ticker, classCode)
	if err != nil {
		return "", fmt.Errorf("поиск инструмента: %w", err)
	}
	in := resp.GetInstrument()
	_, err = pool.Exec(ctx,
		`INSERT INTO instruments (uid, ticker, class_code, name)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (uid) DO UPDATE SET
			ticker = EXCLUDED.ticker, class_code = EXCLUDED.class_code, name = EXCLUDED.name`,
		in.GetUid(), in.GetTicker(), in.GetClassCode(), in.GetName())
	if err != nil {
		return "", fmt.Errorf("сохранение инструмента: %w", err)
	}
	return in.GetUid(), nil
}

func loadWindow(ctx context.Context, pool *pgxpool.Pool, market *investgo.MarketDataServiceClient,
	uid string, from, to time.Time) (saved int, err error) {

	resp, err := market.GetCandles(uid, pb.CandleInterval_CANDLE_INTERVAL_5_SEC,
		from, to, pb.GetCandlesRequest_CANDLE_SOURCE_UNSPECIFIED, 0)
	if err != nil {
		return 0, fmt.Errorf("запрос свечей: %w", err)
	}
	batch := candleBatch(uid, resp.GetCandles())
	if batch.Len() == 0 {
		return 0, nil
	}
	// Пакет выполняется одной транзакцией: либо всё окно, либо ничего.
	br := pool.SendBatch(ctx, batch)
	defer func() {
		if cerr := br.Close(); cerr != nil && err == nil {
			saved, err = 0, fmt.Errorf("завершение пакета: %w", cerr)
		}
	}()
	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			return 0, fmt.Errorf("сохранение свечей: %w", err)
		}
	}
	return batch.Len(), nil
}

// candleBatch пропускает незакрытые свечи: их цены ещё изменятся.
func candleBatch(uid string, candles []*pb.HistoricCandle) *pgx.Batch {
	batch := &pgx.Batch{}
	for _, c := range candles {
		if !c.GetIsComplete() {
			continue
		}
		// DO UPDATE исправляет свечи, которые раньше сохранились незакрытыми.
		batch.Queue(
			`INSERT INTO candles (instrument_id, ts, open, high, low, close, volume)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (instrument_id, ts) DO UPDATE SET
				open = EXCLUDED.open, high = EXCLUDED.high, low = EXCLUDED.low,
				close = EXCLUDED.close, volume = EXCLUDED.volume`,
			uid, c.GetTime().AsTime(),
			toNumeric(c.GetOpen()), toNumeric(c.GetHigh()),
			toNumeric(c.GetLow()), toNumeric(c.GetClose()), c.GetVolume())
	}
	return batch
}

// toNumeric переводит цену в NUMERIC без потери точности, nil превращается в NULL.
func toNumeric(q *pb.Quotation) pgtype.Numeric {
	if q == nil {
		return pgtype.Numeric{}
	}
	n := new(big.Int).Mul(big.NewInt(q.GetUnits()), big.NewInt(1_000_000_000))
	n.Add(n, big.NewInt(int64(q.GetNano())))
	return pgtype.Numeric{Int: n, Exp: -9, Valid: true}
}

// runTrade открывает и сопровождает одну сделку в песочнице.
func runTrade(ctx context.Context, client *investgo.Client, logger *zap.Logger,
	ticker string, side Side, lots int64) error {

	// Счёт песочницы SDK находит или открывает сам при создании клиента.
	accountID := client.Config.AccountId
	if accountID == "" {
		return errors.New("нет открытого счёта в песочнице")
	}
	resp, err := client.NewInstrumentsServiceClient().InstrumentByTicker(ticker, classCode)
	if err != nil {
		return fmt.Errorf("поиск %s: %w", ticker, err)
	}
	sandbox := client.NewSandboxServiceClient()
	if err := ensureCash(sandbox, accountID); err != nil {
		return err
	}
	broker := &SandboxBroker{Sandbox: sandbox, Market: client.NewMarketDataServiceClient(), AccountID: accountID}
	return Trade(ctx, broker, logger, resp.GetInstrument().GetUid(), side, lots, DefaultRules, time.Second)
}

// ensureCash пополняет счёт, только если рублей мало, а не при каждом запуске.
func ensureCash(sandbox *investgo.SandboxServiceClient, accountID string) error {
	pos, err := sandbox.GetSandboxPositions(accountID)
	if err != nil {
		return fmt.Errorf("остаток на счёте: %w", err)
	}
	for _, m := range pos.GetMoney() {
		if strings.EqualFold(m.GetCurrency(), "rub") && m.GetUnits() >= minCashRub {
			return nil
		}
	}
	_, err = sandbox.SandboxPayIn(&investgo.SandboxPayInRequest{
		AccountId: accountID, Currency: "RUB", Unit: payInRub,
	})
	if err != nil {
		return fmt.Errorf("пополнение счёта: %w", err)
	}
	return nil
}

// loadTickersFromFile берёт первую колонку файла, пропуская заголовок и пустые строки.
func loadTickersFromFile(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("файл тикеров: %w", err)
	}
	defer file.Close()

	var tickers []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimPrefix(scanner.Text(), "\ufeff") // BOM от Excel
		if i := strings.IndexAny(line, ",;\t"); i >= 0 {
			line = line[:i]
		}
		t := strings.ToUpper(strings.Trim(line, " \"\r"))
		if t == "" || t == "TICKER" || t == "ТИКЕР" {
			continue
		}
		tickers = append(tickers, t)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("чтение %s: %w", path, err)
	}
	if len(tickers) == 0 {
		return nil, fmt.Errorf("в %s нет тикеров", path)
	}
	return tickers, nil
}
