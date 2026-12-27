package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	pb "github.com/Invest-SDK/invest-go/proto"
)

func TestCandleBatch(t *testing.T) {
	b := candleBatch("uid-1", []*pb.HistoricCandle{
		{IsComplete: true, Volume: 7, Open: &pb.Quotation{Units: 250, Nano: 123456789}},
		{IsComplete: false},
	})
	if b.Len() != 1 {
		t.Fatalf("незакрытая свеча не отфильтрована: %d", b.Len())
	}
	args := b.QueuedQueries[0].Arguments
	if args[0] != "uid-1" || args[6] != int64(7) {
		t.Fatalf("неверные аргументы: %v", args)
	}
}

func TestToNumeric(t *testing.T) {
	for _, c := range []struct {
		q    *pb.Quotation
		want any
	}{
		{&pb.Quotation{Units: 250, Nano: 123456789}, "250.123456789"},
		{&pb.Quotation{Units: 0, Nano: 5}, "0.000000005"},
		{&pb.Quotation{Units: -1, Nano: -500000000}, "-1.500000000"},
		{nil, nil},
	} {
		got, err := toNumeric(c.q).Value()
		if err != nil || got != c.want {
			t.Errorf("%v: получили %v (%v), ждали %v", c.q, got, err, c.want)
		}
	}
}

func TestLoadTickers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.csv")
	if err := os.WriteFile(path, []byte("\ufeffticker;name\r\nSBER;Сбер\r\n\r\ngazp\r\n\"LKOH\",x\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadTickersFromFile(path)
	if err != nil || !slices.Equal(got, []string{"SBER", "GAZP", "LKOH"}) {
		t.Fatalf("получили %v, %v", got, err)
	}
	if _, err := loadTickersFromFile(path + ".нет"); err == nil {
		t.Fatal("ждали ошибку для отсутствующего файла")
	}
}
