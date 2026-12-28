package pgserverless

import (
	"encoding/binary"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"

	"github.com/sferarc/pgserverless/pgfake"
)

// pgNumeric lays a numeric out as numeric_send does: ndigits, weight, sign, dscale, then base-10000 digits.
func pgNumeric(weight int16, sign uint16, dscale int16, digits ...uint16) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(digits)))
	b = binary.BigEndian.AppendUint16(b, uint16(weight))
	b = binary.BigEndian.AppendUint16(b, sign)
	b = binary.BigEndian.AppendUint16(b, uint16(dscale))
	for _, d := range digits {
		b = binary.BigEndian.AppendUint16(b, d)
	}
	return b
}

// binaryNumericArray lays elements out as a numeric[] with the given dimensions; a nil element is NULL.
func binaryNumericArray(dims []int, elems ...[]byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(dims)))
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, oidNumeric)
	for _, d := range dims {
		b = binary.BigEndian.AppendUint32(b, uint32(d))
		b = binary.BigEndian.AppendUint32(b, 1)
	}
	for _, e := range elems {
		if e == nil {
			b = binary.BigEndian.AppendUint32(b, 0xffffffff)
			continue
		}
		b = binary.BigEndian.AppendUint32(b, uint32(len(e)))
		b = append(b, e...)
	}
	return b
}

var (
	pgZeroScale2 = pgNumeric(0, 0, 2)
	pgOnePoint50 = pgNumeric(0, 0, 2, 1, 5000)
)

// PostgreSQL sends a zero numeric with no digits and only its display scale, so a numeric(10,2) balance of 0.00 came back "0" beside "1.50".
func TestConformance_NumericZeroKeepsItsScale(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT n, a, g FROM t", pgfake.Result{
		Cols: []pgfake.Col{{Name: "n", TypeOID: oidNumeric}, {Name: "a", TypeOID: oidNumericArr}, {Name: "g", TypeOID: oidNumericArr}},
		Rows: [][]any{{
			pgfake.RawColumn(pgZeroScale2),
			pgfake.RawColumn(binaryNumericArray([]int{3}, pgZeroScale2, nil, pgOnePoint50)),
			pgfake.RawColumn(binaryNumericArray([]int{2, 2}, pgZeroScale2, pgOnePoint50, nil, pgNumeric(0, 0, 3))),
		}},
		Tag: "SELECT 1",
	})

	rows := rowsJSON(t, pg, "SELECT n, a, g FROM t")
	assert.JSONEq(t, `"0.00"`, string(rows[0]["n"]))
	assert.JSONEq(t, `["0.00",null,"1.50"]`, string(rows[0]["a"]))
	assert.JSONEq(t, `[["0.00","1.50"],[null,"0.000"]]`, string(rows[0]["g"]))
}

// binaryNumrange lays a numrange out as range_send does: the flag byte, then each finite bound with its length.
func binaryNumrange(flags byte, bounds ...[]byte) []byte {
	b := []byte{flags}
	for _, bound := range bounds {
		b = binary.BigEndian.AppendUint32(b, uint32(len(bound)))
		b = append(b, bound...)
	}
	return b
}

// binaryNummultirange lays ranges out as multirange_send does: a count, then each range with its length.
func binaryNummultirange(ranges ...[]byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(ranges)))
	for _, r := range ranges {
		b = binary.BigEndian.AppendUint32(b, uint32(len(r)))
		b = append(b, r...)
	}
	return b
}

func binaryNumrangeArray(dims []int, elems ...[]byte) []byte {
	raw := binaryNumericArray(dims, elems...)
	binary.BigEndian.PutUint32(raw[8:], pgtype.NumrangeOID)
	return raw
}

// The lower-inclusive flag bit of range_send's leading byte.
const rangeFlagLowerInclusive = 0x02

var (
	pgTwoPoint5         = pgNumeric(0, 0, 1, 2, 5000)
	numrangeZeroToOne50 = binaryNumrange(rangeFlagLowerInclusive, pgZeroScale2, pgOnePoint50)
)

// Guards the pgx behaviour that keeps a binary numeric zero scale: before pgx 5.14.0 dropped it, so numrange(0.00, 1.50) came back "[0,1.50)" where PostgreSQL prints "[0.00,1.50)".
func TestConformance_NumrangeZeroKeepsItsScale(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT r, mr, ra FROM t", pgfake.Result{
		Cols: []pgfake.Col{
			{Name: "r", TypeOID: pgtype.NumrangeOID},
			{Name: "mr", TypeOID: pgtype.NummultirangeOID},
			{Name: "ra", TypeOID: pgtype.NumrangeArrayOID},
		},
		Rows: [][]any{{
			pgfake.RawColumn(numrangeZeroToOne50),
			pgfake.RawColumn(binaryNummultirange(numrangeZeroToOne50, binaryNumrange(rangeFlagLowerInclusive, pgTwoPoint5, pgNumeric(0, 0, 1, 3)))),
			pgfake.RawColumn(binaryNumrangeArray([]int{2, 1}, numrangeZeroToOne50, binaryNumrange(rangeFlagLowerInclusive, pgOnePoint50, pgTwoPoint5))),
		}},
		Tag: "SELECT 1",
	})

	rows := rowsJSON(t, pg, "SELECT r, mr, ra FROM t")
	assert.JSONEq(t, `"[0.00,1.50)"`, string(rows[0]["r"]))
	assert.JSONEq(t, `"{[0.00,1.50),[2.5,3.0)}"`, string(rows[0]["mr"]))
	assert.JSONEq(t, `[["[0.00,1.50)"],["[1.50,2.5)"]]`, string(rows[0]["ra"]))
}
