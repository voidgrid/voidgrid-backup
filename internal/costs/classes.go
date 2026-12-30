package costs

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// ClassPrices is what a storage class other than Standard costs. What is not
// here, such as leaving the provider's network and listing, costs the same as
// in Standard. No free allowance applies to them.
type ClassPrices struct {
	Storage   *int64 `json:"storage,omitempty"`   // a GB for a month
	Retrieval *int64 `json:"retrieval,omitempty"` // a GB read
	Writes    *int64 `json:"writes,omitempty"`    // a million uploads
	Reads     *int64 `json:"reads,omitempty"`     // a million reads
	MinDays   int64  `json:"min_days,omitempty"`  // shown, not calculated
}

// ClassUse is the part of an account that is in one class.
type ClassUse struct {
	Class  string
	Stored int64
	Used   Usage // of the files in the class; Down is what was retrieved
}

// MonthOf is Month for an account with part of what it stores in classes.
func (p Prices) MonthOf(stored int64, classes []ClassUse) Amount {
	if p.Kind != PerGB {
		return p.Month(stored)
	}
	var out Amount
	for _, c := range classes {
		stored -= c.Stored
		out = out.plus(p.ClassMonth(c))
	}
	return p.Month(max(stored, 0)).plus(out)
}

// ClassMonth is what a month of storing u costs.
func (p Prices) ClassMonth(u ClassUse) Amount {
	if u.Stored <= 0 {
		return Amount{}
	}
	return price(p.Classes[u.Class].Storage, "storage price of "+u.Class, func(v int64) int64 { return mulDiv(u.Stored, v, p.gb()) })
}

// UsedOf is Used for an account of which classes was used in classes. u is all
// of it: a retrieved file is downloaded too.
func (p Prices) UsedOf(stored int64, u Usage, classes []ClassUse) Amount {
	if p.Kind != PerGB {
		return p.Used(stored, u)
	}
	var out Amount
	for _, c := range classes {
		u.Writes, u.Reads = max(u.Writes-c.Used.Writes, 0), max(u.Reads-c.Used.Reads, 0)
		cp := p.Classes[c.Class]
		for _, x := range []struct {
			n, per int64
			price  *int64
			what   string
		}{{c.Used.Down, p.gb(), cp.Retrieval, "retrieval price"}, {c.Used.Writes, unit, cp.Writes, "price of upload requests"},
			{c.Used.Reads, unit, cp.Reads, "price of read requests"}} {
			if x.n > 0 {
				out = out.plus(price(x.price, x.what+" of "+c.Class, func(v int64) int64 { return mulDiv(x.n, v, x.per) }))
			}
		}
	}
	return p.Used(stored, u).plus(out)
}

// OperationOf is Operation for files in class, "" for Standard.
func (p Prices) OperationOf(stored int64, used Usage, classes []ClassUse, op Usage, class string) Amount {
	after := slices.Clone(classes)
	if class != "" {
		i := slices.IndexFunc(after, func(c ClassUse) bool { return c.Class == class })
		if i < 0 {
			after, i = append(after, ClassUse{Class: class}), len(after)
		}
		after[i].Used = after[i].Used.Add(op)
	}
	then := p.UsedOf(stored, used.Add(op), after)
	if !then.Known() {
		return then
	}
	return Amount{Micros: max(then.Micros-p.UsedOf(stored, used, classes).Micros, 0)}
}

// ClassNames are the classes there are prices for.
func (p Prices) ClassNames() []string { return slices.Sorted(maps.Keys(p.Classes)) }

var className = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,40}$`)

func (p Prices) validateClasses() error {
	if len(p.Classes) > 20 {
		return errors.New("there can be prices for at most 20 storage classes")
	}
	for id, c := range p.Classes {
		if !className.MatchString(id) {
			return fmt.Errorf("%q is not a storage class", id)
		}
		for _, v := range []*int64{c.Storage, c.Retrieval, c.Writes, c.Reads} {
			if v != nil && (*v < 0 || *v > maxPrice) {
				return errors.New("a price must be from 0 to 1000000")
			}
		}
		if c.MinDays < 0 || c.MinDays > 3650 {
			return errors.New("the minimum time must be up to 3650 days")
		}
	}
	return nil
}

// Class is a storage class a provider has besides Standard, whose files can be
// read at once.
type Class struct {
	ID, Name, Note string
	Prices         ClassPrices
}

func class(id, name, note string, minDays int64, storage, retrieval, writes, reads string) Class {
	return Class{ID: id, Name: name, Note: note, Prices: ClassPrices{Storage: micros(storage), Retrieval: micros(retrieval),
		Writes: micros(writes), Reads: micros(reads), MinDays: minDays}}
}

const oneZone = "one location only"

// Pattern matches the provider's addresses, for the browser. "" for none.
func (s Shipped) Pattern() string {
	if s.hosts == nil {
		return ""
	}
	return strings.TrimPrefix(s.hosts.String(), "(?i)")
}

// ClassName is what the provider at an address calls a class.
func ClassName(addr, id string) string {
	for _, s := range ForHost(addr) {
		for _, c := range s.Classes {
			if c.ID == id {
				return c.Name
			}
		}
	}
	return id
}

// CheckClass refuses a class the provider at an address does not have, as far
// as this program knows. Of an unknown provider anything is accepted.
func CheckClass(addr, id string) error {
	fit := ForHost(addr)
	if id == "" || len(fit) == 0 {
		return nil
	}
	var has []string
	for _, c := range fit[0].Classes {
		if c.ID == id {
			return nil
		}
		has = append(has, c.Name+" ("+c.ID+")")
	}
	if len(has) == 0 {
		return fmt.Errorf("%s has no storage class other than Standard that is known here; choose Standard", fit[0].Name)
	}
	return fmt.Errorf("%s has no class %s that can be read at once; choose Standard, %s", fit[0].Name, id, strings.Join(has, ", "))
}

// Text describes a class and its prices in a currency, for a list to choose from.
func (c Class) Text(cur string) string {
	parts := []string{"price not known here"}
	if c.Prices.Storage != nil {
		parts[0] = sign(cur) + MoneyText(c.Prices.Storage) + " a GB per month"
	}
	if c.Prices.Retrieval != nil {
		parts = append(parts, sign(cur)+MoneyText(c.Prices.Retrieval)+" a GB to read back")
	}
	if c.Prices.MinDays > 0 {
		parts = append(parts, fmt.Sprintf("charged for at least %d days", c.Prices.MinDays))
	}
	if c.Note != "" {
		parts = append(parts, c.Note)
	}
	return c.Name + ": " + strings.Join(parts, ", ")
}
