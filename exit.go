package main

import "fmt"

// Логика выхода из позиции. Без сети и SDK, поэтому легко тестируется.
//
// Цены хранятся в int64 с 9 знаками после запятой (250.5 руб = 250_500_000_000),
// проценты в базисных пунктах: 1% = 100, 3.5% = 350.

type Side int

const (
	Long  Side = 1  // купили, ждём роста, закрываем продажей
	Short Side = -1 // продали в долг, ждём падения, закрываем покупкой
)

func (s Side) String() string {
	if s == Short {
		return "SHORT"
	}
	return "LONG"
}

type ExitReason string

const (
	Hold         ExitReason = ""
	StopLoss     ExitReason = "STOP_LOSS"
	TrailingTake ExitReason = "TRAILING_TAKE"
)

type ExitRules struct {
	StopLossBP int64 // убыток, при котором выходим
	ActivateBP int64 // прибыль, с которой включается защита прибыли
	TrailBP    int64 // отступ от максимальной прибыли (в % от цены входа)
}

// DefaultRules: стоп -2%; после +4% выход при откате на 0.5% (4% -> 3.5%).
var DefaultRules = ExitRules{StopLossBP: 200, ActivateBP: 400, TrailBP: 50}

func (r ExitRules) Validate() error {
	if r.StopLossBP <= 0 || r.StopLossBP >= 10000 {
		return fmt.Errorf("StopLossBP должен быть от 1 до 9999, сейчас %d", r.StopLossBP)
	}
	if r.TrailBP <= 0 || r.TrailBP >= r.ActivateBP {
		return fmt.Errorf("нужно 0 < TrailBP < ActivateBP, сейчас %d и %d", r.TrailBP, r.ActivateBP)
	}
	return nil
}

type Position struct {
	Side  Side
	Entry int64 // фактическая цена входа
	Rules ExitRules

	best  int64 // максимальная прибыль на акцию с момента входа
	armed bool  // прибыль уже доходила до ActivateBP
}

func NewPosition(side Side, entry int64, rules ExitRules) (*Position, error) {
	if side != Long && side != Short {
		return nil, fmt.Errorf("неизвестное направление %d", side)
	}
	if entry <= 0 {
		return nil, fmt.Errorf("цена входа должна быть больше нуля, сейчас %d", entry)
	}
	if err := rules.Validate(); err != nil {
		return nil, err
	}
	return &Position{Side: side, Entry: entry, Rules: rules}, nil
}

// share возвращает bp базисных пунктов от цены входа без переполнения int64.
func (p *Position) share(bp int64) int64 {
	return p.Entry/10000*bp + p.Entry%10000*bp/10000
}

// Update принимает новую цену и сообщает, пора ли закрывать позицию.
func (p *Position) Update(price int64) ExitReason {
	if price <= 0 {
		return Hold // некорректная котировка
	}
	// Для шорта знак обратный: прибыль растёт, когда цена падает.
	profit := (price - p.Entry) * int64(p.Side)

	if profit <= -p.share(p.Rules.StopLossBP) {
		return StopLoss
	}
	if profit > p.best {
		p.best = profit
	}
	if p.best >= p.share(p.Rules.ActivateBP) {
		p.armed = true
	}
	if p.armed && profit <= p.best-p.share(p.Rules.TrailBP) {
		return TrailingTake
	}
	return Hold
}

// StopPrice возвращает цену, на которой позиция закроется сейчас.
func (p *Position) StopPrice() int64 {
	if p.armed {
		return p.Entry + int64(p.Side)*(p.best-p.share(p.Rules.TrailBP))
	}
	return p.Entry - int64(p.Side)*p.share(p.Rules.StopLossBP)
}
