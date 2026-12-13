package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

//go:embed candy.txt
var candy string

const goodAnswer = "<candy_answer>{\"min_total\":21,\"stars\":12,\"rounds\":9}</candy_answer>"
const badAnswer = "<candy_answer>{\"min_total\":23,\"stars\":5,\"rounds\":18}</candy_answer>"

type Result struct {
	Kind, Answer string
	report       *diagnostic
}

func other(k string) Result { return Result{Kind: k} }

var tag = regexp.MustCompile("(?s)<candy_answer>(.*?)</candy_answer>")
var shapes = regexp.MustCompile("([0-9]+)\\s*(?:颗|个)?\\s*(五角星|圆形)|(五角星|圆形)[^0-9\\n]{0,6}([0-9]+)\\s*(?:颗|个)?")
var total = regexp.MustCompile("(?:共|最少|最小总数|最终答案|答案是|结论)[^0-9\\n]{0,8}([0-9]+)\\s*(?:颗|$)")
var sentences = regexp.MustCompile("[。；;！!?？\\n]+")
var conclusion = regexp.MustCompile("最终答案|答案是|结论|综上|因此|所以|最少|最小总数|最终取")
var lead = regexp.MustCompile("[,，]\\s*(?:最终答案|答案是|结论|综上所述|综上|因此|所以|最终取)")

func parseAnswer(data string) ([3]int, bool) {
	var a [3]int
	data = strings.TrimSpace(data)
	const fence = "\x60\x60\x60"
	if strings.HasPrefix(data, fence) && strings.HasSuffix(data, fence) {
		data = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(data, fence), fence)), "json"))
	}
	d := json.NewDecoder(strings.NewReader(data))
	t, e := d.Token()
	if e != nil || t != json.Delim('{') {
		return a, false
	}
	keys := map[string]int{"min_total": 0, "stars": 1, "rounds": 2}
	for d.More() {
		key, e := d.Token()
		if e != nil {
			return a, false
		}
		k, ok := key.(string)
		if !ok {
			return a, false
		}
		p, ok := keys[k]
		if !ok {
			return a, false
		}
		var v *int
		if d.Decode(&v) != nil || v == nil || *v < 0 || *v > 100000 {
			return a, false
		}
		a[p] = *v
		delete(keys, k)
	}
	end, e := d.Token()
	if e != nil || end != json.Delim('}') || len(keys) != 0 {
		return a, false
	}
	_, e = d.Token()
	return a, e == io.EOF
}
func grade(reply string) Result {
	blocks := tag.FindAllStringSubmatch(reply, -1)
	if len(blocks) == 0 {
		return other("格式告警")
	}
	var a [3]int
	for i, v := range blocks {
		x, ok := parseAnswer(v[1])
		if !ok {
			return other("格式告警")
		}
		if i != 0 && x != a {
			return other("结论冲突")
		}
		a = x
	}
	prose := tag.ReplaceAllString(reply, "")
	if strings.Contains(prose, "candy_answer") {
		return other("格式告警")
	}
	clauses := sentences.Split(strings.TrimSpace(prose), -1)
	checked := 0
	for i := len(clauses) - 1; i >= 0 && checked < 5; i-- {
		part := strings.TrimSpace(clauses[i])
		if part == "" {
			continue
		}
		checked++
		if pos := lead.FindAllStringIndex(part, -1); len(pos) > 0 {
			part = part[pos[len(pos)-1][0]:]
		}
		if !conclusion.MatchString(part) && !(checked == 1 && shapes.MatchString(part)) {
			continue
		}
		for _, g := range shapes.FindAllStringSubmatch(part, -1) {
			name, n := g[2], g[1]
			if name == "" {
				name, n = g[3], g[4]
			}
			want := a[1]
			if name == "圆形" {
				want = a[2]
			}
			if v, e := strconv.Atoi(n); e != nil || v != want {
				return other("结论冲突")
			}
		}
		for _, g := range total.FindAllStringSubmatch(shapes.ReplaceAllString(part, " "), -1) {
			if v, e := strconv.Atoi(g[1]); e != nil || v != a[0] {
				return other("结论冲突")
			}
		}
		break
	}
	kind := "答错"
	if a == [3]int{21, 12, 9} {
		kind = "通过"
	}
	return Result{Kind: kind, Answer: fmt.Sprintf("%d（%d★ + %d●）", a[0], a[1], a[2])}
}
