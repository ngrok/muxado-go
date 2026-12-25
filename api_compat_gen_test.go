package muxado_test

// This file writes api_compat_test.go, which pins the public API, and checks
// that the copy in the repository is current. After an intended API change,
// regenerate it with:
//
//	go test -run TestAPICompatIsCurrent -update-api .
//
// If the change stops the package from building, delete api_compat_test.go
// first. golang.org/x/exp/apidiff answers a similar question, but needs a
// module download and a baseline release; this check works offline, runs
// with the ordinary tests, and also catches methods added to interfaces.

import (
	"bytes"
	"flag"
	"fmt"
	"go/format"
	"go/importer"
	"go/token"
	"go/types"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var updateAPI = flag.Bool("update-api", false, "rewrite api_compat_test.go from the current API")

func TestAPICompatIsCurrent(t *testing.T) {
	want, err := generateAPICompat()
	if err != nil {
		t.Fatal(err)
	}
	if *updateAPI {
		if err := os.WriteFile("api_compat_test.go", want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile("api_compat_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the public API changed: api_compat_test.go no longer describes it. If the change is intended " +
			"and backward compatible, regenerate it with: go test -run TestAPICompatIsCurrent -update-api . " +
			"(see the file's header for breaking changes)")
	}
}

var apiImports map[string]string

func apiQual(p *types.Package) string {
	name := p.Name()
	switch p.Path() {
	case "golang.ngrok.com/muxado/v2":
		name = "muxado"
	}
	apiImports[p.Path()] = name
	return name
}

func apiType(t types.Type) string { return types.TypeString(t, apiQual) }

// apiParams renders a signature's parameter types and its result list.
func apiParams(sig *types.Signature) (params []string, results string) {
	for i := 0; i < sig.Params().Len(); i++ {
		t := sig.Params().At(i).Type()
		if sig.Variadic() && i == sig.Params().Len()-1 {
			params = append(params, "..."+apiType(t.(*types.Slice).Elem()))
		} else {
			params = append(params, apiType(t))
		}
	}
	var res []string
	for v := range sig.Results().Variables() {
		res = append(res, apiType(v.Type()))
	}
	switch len(res) {
	case 0:
	case 1:
		results = " " + res[0]
	default:
		results = " (" + strings.Join(res, ", ") + ")"
	}
	return params, results
}

// apiSig renders a func type for sig, with recv as its first parameter if
// it is not empty: the type of a method expression.
func apiSig(recv string, sig *types.Signature) string {
	params, results := apiParams(sig)
	if recv != "" {
		params = append([]string{recv}, params...)
	}
	return "func(" + strings.Join(params, ", ") + ")" + results
}

// apiStubMethod renders a method for a stub type.
func apiStubMethod(stub string, m *types.Func) string {
	params, results := apiParams(m.Type().(*types.Signature))
	return fmt.Sprintf("func (%s) %s(%s)%s { panic(\"stub\") }", stub, m.Name(), strings.Join(params, ", "), results)
}

// apiFields returns the exported fields that can be selected on a value of
// named, sorted: its own, its embedded fields themselves, and the fields
// promoted from them.
func apiFields(named *types.Named) []*types.Var {
	names := map[string]bool{}
	seen := map[*types.Named]bool{}
	var walk func(st *types.Struct)
	walk = func(st *types.Struct) {
		for f := range st.Fields() {
			if f.Exported() {
				names[f.Name()] = true
			}
			if !f.Embedded() {
				continue
			}
			t := f.Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			if n, ok := types.Unalias(t).(*types.Named); ok && !seen[n] {
				seen[n] = true
				if inner, ok := n.Underlying().(*types.Struct); ok {
					walk(inner)
				}
			}
		}
	}
	walk(named.Underlying().(*types.Struct))
	var out []*types.Var
	for name := range names {
		// the selector rules decide which field a name reaches, if any
		obj, _, _ := types.LookupFieldOrMethod(named, true, named.Obj().Pkg(), name)
		if v, ok := obj.(*types.Var); ok && v.IsField() {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

type apiConst struct{ name, val string }

// generateAPICompat type-checks muxado/v2 and muxado/v2/frame from source
// and renders an assertion for every exported identifier.
func generateAPICompat() ([]byte, error) {
	apiImports = map[string]string{}
	apiUntypedUsed = map[string]string{}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "source", nil)
	var body, stubs bytes.Buffer
	var cs []apiConst
	underlying := map[string]bool{}
	for _, path := range []string{"golang.ngrok.com/muxado/v2", "golang.ngrok.com/muxado/v2/frame"} {
		pkg, err := imp.Import(path)
		if err != nil {
			return nil, err
		}
		q := apiQual(pkg)
		fmt.Fprintf(&body, "\n// %s\n", path)
		names := pkg.Scope().Names()
		sort.Strings(names)
		for _, n := range names {
			obj := pkg.Scope().Lookup(n)
			if !obj.Exported() {
				continue
			}
			ref := q + "." + n
			switch o := obj.(type) {
			case *types.Const:
				if b, ok := o.Type().(*types.Basic); ok && b.Info()&types.IsUntyped != 0 {
					// an untyped constant converts to a locally defined type,
					// a typed one doesn't, so this fails if it gains a type
					fmt.Fprintf(&body, "var _ %s = %s\n", apiUntypedName(b), ref)
				} else {
					fmt.Fprintf(&body, "var _ %s = %s\n", apiType(o.Type()), ref)
				}
				cs = append(cs, apiConst{ref, o.Val().ExactString()})
			case *types.Var:
				fmt.Fprintf(&body, "var _ *%s = &%s\n", apiType(o.Type()), ref)
			case *types.Func:
				sig := o.Type().(*types.Signature)
				if sig.TypeParams().Len() > 0 {
					fmt.Fprintf(&body, "// %s is generic, which this file does not pin yet.\n", ref)
					continue
				}
				fmt.Fprintf(&body, "var _ %s = %s\n", apiSig("", sig), ref)
			case *types.TypeName:
				if alias, ok := o.Type().(*types.Alias); ok {
					fmt.Fprintf(&body, "var _ *%s = (*%s)(nil)\n", apiType(types.Unalias(alias)), ref)
					continue
				}
				named := o.Type().(*types.Named)
				if named.TypeParams().Len() > 0 {
					fmt.Fprintf(&body, "// %s is generic, which this file does not pin yet.\n", ref)
					continue
				}
				switch u := named.Underlying().(type) {
				case *types.Basic:
					underlying[u.Name()] = true
					fmt.Fprintf(&body, "var _ = %s[%s]\n", apiUnderlying(u.Name()), ref)
				case *types.Struct:
					var fields []string
					for _, f := range apiFields(named) {
						fields = append(fields, fmt.Sprintf("var _ *%s = &v.%s", apiType(f.Type()), f.Name()))
					}
					if len(fields) > 0 {
						fmt.Fprintf(&body, "var _ = func(v *%s) {\n\t%s\n}\n", ref, strings.Join(fields, "\n\t"))
					} else {
						fmt.Fprintf(&body, "var _ %s\n", ref)
					}
				case *types.Interface:
					allExported := true
					for method := range u.Methods() {
						if !method.Exported() {
							allExported = false
						}
					}
					for m := range u.Methods() {
						if m.Exported() {
							fmt.Fprintf(&body, "var _ %s = %s.%s\n", apiSig(ref, m.Type().(*types.Signature)), ref, m.Name())
						}
					}
					if allExported {
						stub := "apiStub" + strings.ToUpper(q[:1]) + q[1:] + n
						var sb bytes.Buffer
						fmt.Fprintf(&sb, "\n// %s implements exactly %s's methods, so adding one breaks the build.\ntype %s struct{}\n\n", stub, ref, stub)
						for method := range u.Methods() {
							fmt.Fprintln(&sb, apiStubMethod(stub, method))
						}
						fmt.Fprintf(&sb, "\nvar _ %s = %s{}\n", ref, stub)
						// a stub naming an unexported type can't be written here;
						// skip that one alone and keep the others
						if apiUnexportedRef.Match(sb.Bytes()) {
							fmt.Fprintf(&stubs, "\n// %s's method set is not pinned, a method names an unexported type.\n", ref)
						} else {
							stubs.Write(sb.Bytes())
						}
					}
				default:
					fmt.Fprintf(&body, "var _ %s\n", ref)
				}
				// methods
				for _, ptr := range []bool{false, true} {
					var t types.Type = named
					recv := ref
					if ptr {
						t = types.NewPointer(named)
						recv = "*" + ref
					}
					if _, isIface := named.Underlying().(*types.Interface); isIface {
						break
					}
					ms := types.NewMethodSet(t)
					for sel := range ms.Methods() {
						m := sel.Obj().(*types.Func)
						if !m.Exported() {
							continue
						}
						// pointer pass: only methods not already in the value set
						if ptr && types.NewMethodSet(named).Lookup(m.Pkg(), m.Name()) != nil {
							continue
						}
						expr := ref + "." + m.Name()
						if ptr {
							expr = "(*" + ref + ")." + m.Name()
						}
						fmt.Fprintf(&body, "var _ %s = %s\n", apiSig(recv, m.Type().(*types.Signature)), expr)
					}
				}
			}
		}
	}
	var out bytes.Buffer
	out.WriteString(`// Code generated by TestAPICompatIsCurrent; DO NOT EDIT.

// This file pins the public API of muxado/v2 and muxado/v2/frame. Every
// exported constant, variable, function and type is asserted with its exact
// type or signature, and so is every exported struct field and method that
// callers can select, including those promoted through embedding. Removing
// or changing one breaks the build. Interfaces whose methods are all
// exported also get a stub that implements exactly those methods, so adding
// a method (which breaks every outside implementation) breaks the build too.
// Constant values are on the wire, so TestAPIConstantValues checks them.
// Generic identifiers are not pinned yet; the generator notes any it finds.
//
// Never edit this file to make a build pass: whatever broke it breaks
// existing callers. After an intended, backward-compatible change, such as a
// new exported identifier, regenerate it:
//
//	go test -run TestAPICompatIsCurrent -update-api .
//
// A deliberate breaking change stops this package from building, so delete
// this file first, then regenerate it.

package muxado_test

import (
`)
	var std, mod []string
	for p := range apiImports {
		if strings.Contains(p, ".") {
			mod = append(mod, p)
		} else {
			std = append(std, p)
		}
	}
	sort.Strings(std)
	sort.Strings(mod)
	for _, p := range std {
		fmt.Fprintf(&out, "\t%q\n", p)
	}
	out.WriteString("\t\"testing\"\n\n")
	for _, p := range mod {
		if apiImports[p] == "muxado" {
			fmt.Fprintf(&out, "\tmuxado %q\n", p)
		} else {
			fmt.Fprintf(&out, "\t%q\n", p)
		}
	}
	out.WriteString(")\n")
	var us []string
	for u := range underlying {
		us = append(us, u)
	}
	sort.Strings(us)
	for _, u := range us {
		fmt.Fprintf(&out, "\n// %s compiles only for types whose underlying type is exactly %s.\nfunc %s[T ~%s]() {}\n", apiUnderlying(u), u, apiUnderlying(u), u)
	}
	var uts []string
	for n := range apiUntypedUsed {
		uts = append(uts, n)
	}
	sort.Strings(uts)
	for _, n := range uts {
		fmt.Fprintf(&out, "\n// %s takes untyped constants only: one that gains a type no longer converts.\ntype %s %s\n", n, n, apiUntypedUsed[n])
	}
	// An exported identifier can mention an unexported type, which this file
	// can't name: note those lines rather than write code that won't build.
	for line := range strings.SplitAfterSeq(body.String(), "\n") {
		if apiUnexportedRef.MatchString(line) {
			indent := line[:len(line)-len(strings.TrimLeft(line, "\t"))]
			fmt.Fprintf(&out, "%s// not pinned, it names an unexported type: %s", indent, strings.TrimLeft(line, "\t"))
			continue
		}
		out.WriteString(line)
	}
	out.Write(stubs.Bytes())
	// == against the exact value works for any kind of constant
	out.WriteString("\nfunc TestAPIConstantValues(t *testing.T) {\n\tfor _, c := range []struct {\n\t\tname, want string\n\t\tok         bool\n\t}{\n")
	for _, c := range cs {
		fmt.Fprintf(&out, "\t\t{%q, %q, %s == %s},\n", c.name, c.val, c.name, c.val)
	}
	out.WriteString("\t} {\n\t\tif !c.ok {\n\t\t\tt.Errorf(\"%s changed value, want %s\", c.name, c.want)\n\t\t}\n\t}\n}\n")
	return format.Source(out.Bytes())
}

// apiUntyped maps an untyped constant's kind to a type defined in the
// generated file, so typed and untyped constants are told apart.
var apiUntyped = map[types.BasicKind][2]string{
	types.UntypedBool:    {"apiUntypedBool", "bool"},
	types.UntypedInt:     {"apiUntypedInt", "int64"},
	types.UntypedRune:    {"apiUntypedRune", "rune"},
	types.UntypedFloat:   {"apiUntypedFloat", "float64"},
	types.UntypedComplex: {"apiUntypedComplex", "complex128"},
	types.UntypedString:  {"apiUntypedString", "string"},
}

// apiUntypedName names the local type an untyped constant is assigned to,
// and records it so the generated file declares it.
func apiUntypedName(b *types.Basic) string {
	t := apiUntyped[b.Kind()]
	apiUntypedUsed[t[0]] = t[1]
	return t[0]
}

var apiUntypedUsed map[string]string

// apiUnexportedRef matches a reference to an unexported identifier of
// either package.
var apiUnexportedRef = regexp.MustCompile(`\b(muxado|frame)\.[a-z_]`)

// apiUnderlying names the helper that pins an underlying basic type.
func apiUnderlying(basic string) string {
	return "underlying" + strings.ToUpper(basic[:1]) + basic[1:]
}
