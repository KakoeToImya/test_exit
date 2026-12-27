package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
)

const rub = int64(1_000_000_000)

func TestExitRules(t *testing.T) {
	// Цены в сотых рубля, вход по 100.00.
	cases := []struct {
		name   string
		side   Side
		prices []int64
		want   ExitReason
		at     int // на какой цене сработало, -1 если не сработало
	}{
		{"лонг: +2% и откат не продаём", Long, []int64{10200, 10100, 10000}, Hold, -1},
		{"лонг: 3.5% по пути вверх не продаём", Long, []int64{10350, 10399}, Hold, -1},
		{"лонг: 4% -> 3.5%", Long, []int64{10400, 10351, 10350}, TrailingTake, 2},
		{"лонг: 6% -> 5.5%", Long, []int64{10400, 10600, 10551, 10550}, TrailingTake, 3},
		{"лонг: стоп", Long, []int64{9801, 9800}, StopLoss, 1},
		{"лонг: обвал после +4%", Long, []int64{10400, 9700}, StopLoss, 1},
		{"шорт: -2% и откат не закрываем", Short, []int64{9800, 9900, 10000}, Hold, -1},
		{"шорт: 4% -> 3.5%", Short, []int64{9600, 9649, 9650}, TrailingTake, 2},
		{"шорт: 6% -> 5.5%", Short, []int64{9600, 9400, 9449, 9450}, TrailingTake, 3},
		{"шорт: стоп", Short, []int64{10199, 10200}, StopLoss, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := NewPosition(c.side, 100*rub, DefaultRules)
			if err != nil {
				t.Fatal(err)
			}
			got, at := Hold, -1
			for i, x := range c.prices {
				if got = p.Update(x * rub / 100); got != Hold {
					at = i
					break
				}
			}
			if got != c.want || at != c.at {
				t.Fatalf("получили %q на %d, ждали %q на %d", got, at, c.want, c.at)
			}
		})
	}
}

type fakeBroker struct {
	prices   []int64
	postErrs int     // сколько первых отправок на закрытие вернут ошибку
	fills    []int64 // сколько лотов исполнит каждая принятая заявка
	dirs     []Side
	lots     []int64
}

func (f *fakeBroker) LastPrice(string) (int64, error) {
	p := f.prices[0]
	if len(f.prices) > 1 {
		f.prices = f.prices[1:]
	}
	return p * rub, nil
}

func (f *fakeBroker) PostMarket(_ string, dir Side, lots int64, _ string) (string, error) {
	if len(f.dirs) > 0 && f.postErrs > 0 {
		f.postErrs--
		return "", errors.New("сбой сети")
	}
	f.dirs = append(f.dirs, dir)
	f.lots = append(f.lots, lots)
	return "id", nil
}

func (f *fakeBroker) OrderState(string) (OrderResult, error) {
	return OrderResult{Done: true, Executed: f.fills[len(f.dirs)-1], Price: 100 * rub}, nil
}

func TestTradeRetriesAndClosesRemainder(t *testing.T) {
	for _, side := range []Side{Long, Short} {
		f := &fakeBroker{
			prices:   []int64{100, 100 + 5*int64(side), 100 + 4*int64(side)},
			postErrs: 2,
			fills:    []int64{10, 4, 6}, // вход 10, выход 4 + 6
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := Trade(ctx, f, zap.NewNop(), "uid", side, 10, DefaultRules, time.Millisecond)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if len(f.dirs) != 3 || f.dirs[0] != side || f.dirs[1] != -side || f.dirs[2] != -side {
			t.Fatalf("%v: неверные направления %v", side, f.dirs)
		}
		if f.lots[1] != 10 || f.lots[2] != 6 {
			t.Fatalf("%v: неверные объёмы %v", side, f.lots)
		}
	}
}
