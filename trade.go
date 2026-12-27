package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Invest-SDK/invest-go/investgo"
	pb "github.com/Invest-SDK/invest-go/proto"
	"go.uber.org/zap"
)

// Broker описывает всё, что нужно торговому циклу. В тестах подменяется.
type Broker interface {
	LastPrice(uid string) (int64, error)
	// PostMarket выставляет рыночную заявку. key защищает от дублей при повторе.
	PostMarket(uid string, dir Side, lots int64, key string) (orderID string, err error)
	OrderState(orderID string) (OrderResult, error)
}

type OrderResult struct {
	Done     bool  // заявка больше не изменится
	Executed int64 // исполнено лотов
	Price    int64 // средняя цена одной акции
}

// Trade открывает позицию по рынку, ждёт условия выхода и закрывает её целиком.
// Одновременно живёт не больше одной заявки, поэтому стоп и тейк не конфликтуют.
func Trade(ctx context.Context, b Broker, log *zap.Logger, uid string,
	side Side, lots int64, rules ExitRules, poll time.Duration) error {

	if side != Long && side != Short {
		return fmt.Errorf("неизвестное направление %d", side)
	}
	if lots <= 0 {
		return errors.New("количество лотов должно быть больше нуля")
	}
	if err := rules.Validate(); err != nil {
		return err
	}
	last, err := b.LastPrice(uid)
	if err != nil {
		return fmt.Errorf("цена перед входом: %w", err)
	}

	// Вход: лонг открывается покупкой (+1), шорт продажей (-1).
	entry, err := execute(ctx, b, log, uid, side, lots, poll, 3)
	if err != nil {
		return fmt.Errorf("вход, проверьте позицию на счёте: %w", err)
	}
	if entry.Executed == 0 {
		return errors.New("заявка на вход не исполнилась")
	}
	price := entry.Price
	// Защита от ответа, где цена указана не за одну акцию.
	if diff := price - last; diff > last/10 || diff < -last/10 {
		log.Warn("Странная цена исполнения, беру последнюю цену",
			zap.Float64("executed", toRub(price)), zap.Float64("last", toRub(last)))
		price = last
	}
	pos, err := NewPosition(side, price, rules)
	if err != nil {
		return fmt.Errorf("ПОЗИЦИЯ ОТКРЫТА БЕЗ ЗАЩИТЫ: %w", err)
	}
	remaining := entry.Executed
	log.Info("Позиция открыта", zap.Stringer("side", side), zap.Int64("lots", remaining),
		zap.Float64("entry", toRub(price)), zap.Float64("stop", toRub(pos.StopPrice())))

	// Сопровождение.
	reason := Hold
	for reason == Hold {
		if err := sleep(ctx, poll); err != nil {
			return fmt.Errorf("остановлено, ПОЗИЦИЯ ОТКРЫТА (%d лот.): %w", remaining, err)
		}
		cur, err := b.LastPrice(uid)
		if err != nil {
			log.Warn("Нет цены, повторю", zap.Error(err))
			continue
		}
		oldStop := pos.StopPrice()
		reason = pos.Update(cur)
		if stop := pos.StopPrice(); stop != oldStop {
			log.Info("Стоп передвинут", zap.Float64("price", toRub(cur)), zap.Float64("stop", toRub(stop)))
		}
	}
	log.Info("Условие выхода", zap.String("reason", string(reason)))

	// Выход: встречная заявка. Решение уже принято, повторяем до полного закрытия.
	for remaining > 0 {
		res, err := execute(ctx, b, log, uid, -side, remaining, poll, 0)
		if err != nil {
			return fmt.Errorf("остановлено при закрытии, проверьте позицию (до %d лот.): %w", remaining, err)
		}
		remaining -= res.Executed
		log.Info("Закрытие", zap.Int64("executed", res.Executed), zap.Int64("remaining", remaining),
			zap.Float64("price", toRub(res.Price)))
		if remaining > 0 {
			if err := sleep(ctx, poll); err != nil {
				return fmt.Errorf("остановлено, ПОЗИЦИЯ ОТКРЫТА (%d лот.): %w", remaining, err)
			}
		}
	}
	return nil
}

// execute выставляет заявку и ждёт её завершения. maxPosts = 0 означает
// повторять отправку без ограничения. Ключ при повторах один и тот же.
func execute(ctx context.Context, b Broker, log *zap.Logger, uid string,
	dir Side, lots int64, poll time.Duration, maxPosts int) (OrderResult, error) {

	key := investgo.CreateUid()
	var orderID string
	for attempt := 1; ; attempt++ {
		id, err := b.PostMarket(uid, dir, lots, key)
		if err == nil {
			orderID = id
			break
		}
		log.Error("Заявка не принята", zap.Int("attempt", attempt), zap.Error(err))
		if maxPosts > 0 && attempt >= maxPosts {
			return OrderResult{}, err
		}
		if err := sleep(ctx, poll); err != nil {
			return OrderResult{}, err
		}
	}
	for {
		res, err := b.OrderState(orderID)
		if err != nil {
			log.Warn("Нет статуса заявки, повторю", zap.String("order_id", orderID), zap.Error(err))
		} else if res.Done {
			return res, nil
		}
		if err := sleep(ctx, poll); err != nil {
			return OrderResult{}, err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func toRub(nano int64) float64 { return float64(nano) / 1e9 }

// SandboxBroker работает только через методы песочницы:
// реальную заявку он выставить не может.
type SandboxBroker struct {
	Sandbox   *investgo.SandboxServiceClient
	Market    *investgo.MarketDataServiceClient
	AccountID string
}

func (s *SandboxBroker) LastPrice(uid string) (int64, error) {
	resp, err := s.Market.GetLastPrices([]string{uid})
	if err != nil {
		return 0, err
	}
	prices := resp.GetLastPrices()
	if len(prices) == 0 || prices[0].GetPrice() == nil {
		return 0, errors.New("пустой ответ с ценой")
	}
	q := prices[0].GetPrice()
	price := q.GetUnits()*1_000_000_000 + int64(q.GetNano())
	if price <= 0 {
		return 0, errors.New("нулевая цена")
	}
	return price, nil
}

func (s *SandboxBroker) PostMarket(uid string, dir Side, lots int64, key string) (string, error) {
	direction := pb.OrderDirection_ORDER_DIRECTION_BUY
	if dir == Short {
		direction = pb.OrderDirection_ORDER_DIRECTION_SELL
	}
	resp, err := s.Sandbox.PostSandboxOrder(&investgo.PostOrderRequest{
		InstrumentId: uid,
		Quantity:     lots,
		Direction:    direction,
		AccountId:    s.AccountID,
		OrderType:    pb.OrderType_ORDER_TYPE_MARKET,
		OrderId:      key,
	})
	if err != nil {
		return "", err
	}
	return resp.GetOrderId(), nil
}

func (s *SandboxBroker) OrderState(orderID string) (OrderResult, error) {
	resp, err := s.Sandbox.GetSandboxOrderState(s.AccountID, orderID)
	if err != nil {
		return OrderResult{}, err
	}
	res := OrderResult{Executed: resp.GetLotsExecuted()}
	switch resp.GetExecutionReportStatus() {
	case pb.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_FILL,
		pb.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_REJECTED,
		pb.OrderExecutionReportStatus_EXECUTION_REPORT_STATUS_CANCELLED:
		res.Done = true
	}
	if m := resp.GetAveragePositionPrice(); m != nil {
		res.Price = m.GetUnits()*1_000_000_000 + int64(m.GetNano())
	}
	return res, nil
}
