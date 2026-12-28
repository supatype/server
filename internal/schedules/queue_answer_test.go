package schedules

import (
	"reflect"
	"testing"
)

var batchIDs = []string{"0:1", "0:2", "0:3"}

func ack(id string) Ack   { return Ack{ID: id, Kind: kindAck} }
func retry(id string) Ack { return Ack{ID: id, Kind: kindRetry} }

func TestTheAnswerDecidesEachMessageOfTheBatch(t *testing.T) {
	cases := []struct {
		name, body string
		want       []Ack
		ignored    int
	}{
		{"acked, retried and dead", `{"ack":["0:1"],"retry":[{"id":"0:2","after":"1 minute"}],"dead":[{"id":"0:3","reason":"bad address"}]}`,
			[]Ack{ack("0:1"), {ID: "0:2", Kind: kindRetry, After: "1 minute"}, {ID: "0:3", Kind: kindDead, Reason: "bad address"}}, 0},
		{"one not named is retried", `{"ack":["0:1","0:3"]}`, []Ack{ack("0:1"), retry("0:2"), ack("0:3")}, 0},
		{"an empty object retries all", `{}`, []Ack{retry("0:1"), retry("0:2"), retry("0:3")}, 0},
		{"dead beats retry beats ack", `{"ack":["0:1","0:2"],"retry":[{"id":"0:1"},{"id":"0:2"}],"dead":[{"id":"0:2"}]}`,
			[]Ack{retry("0:1"), {ID: "0:2", Kind: kindDead}, retry("0:3")}, 0},
		{"ids outside the batch are ignored", `{"ack":["9:9","0:1"],"dead":[{"id":"8:8"}]}`,
			[]Ack{ack("0:1"), retry("0:2"), retry("0:3")}, 2},
		{"a NUL cannot be stored in a reason", "{\"dead\":[{\"id\":\"0:1\",\"reason\":\"a\\u0000b\"}]}",
			[]Ack{{ID: "0:1", Kind: kindDead, Reason: "ab"}, retry("0:2"), retry("0:3")}, 0},
	}
	for _, c := range cases {
		got, res, ignored := decide(Result{Outcome: OutcomeOK}, []byte(c.body), batchIDs)
		if res.Outcome != OutcomeOK || !reflect.DeepEqual(got, c.want) || ignored != c.ignored {
			t.Errorf("%s: acks %+v result %+v ignored %d, want %+v and %d", c.name, got, res, ignored, c.want, c.ignored)
		}
	}
}

func TestAnAnswerThatDoesNotParseRetriesTheWholeBatch(t *testing.T) {
	bodies := []string{
		"", "ok", "null", `["0:1"]`, `{"ack":"0:1"}`, `{"ack":[1]}`, `{"ack":[null]}`,
		`{"retry":["0:1"]}`, `{"retry":[{"after":"1 second"}]}`, `{"retry":[{"id":"0:1","after":5}]}`,
		`{"dead":[null]}`, `{"ack":["0:1"]} trailing`,
	}
	for _, body := range bodies {
		got, res, _ := decide(Result{Outcome: OutcomeOK}, []byte(body), batchIDs)
		want := []Ack{retry("0:1"), retry("0:2"), retry("0:3")}
		if res.Outcome != OutcomeError || res.Reason == "" || !reflect.DeepEqual(got, want) {
			t.Errorf("body %q: acks %+v result %+v", body, got, res)
		}
	}
}

func TestACallThatFailedRetriesTheWholeBatchWhateverItAnswered(t *testing.T) {
	failed := Result{Outcome: OutcomeRejected, Status: 422}
	got, res, _ := decide(failed, []byte(`{"ack":["0:1","0:2","0:3"]}`), batchIDs)
	if res != failed || !reflect.DeepEqual(got, []Ack{retry("0:1"), retry("0:2"), retry("0:3")}) {
		t.Errorf("acks %+v result %+v", got, res)
	}
}
