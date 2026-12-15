package youtube

import (
	"context"
	"crypto/sha256"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
)

var errTVPlayer = errors.New("unsupported TV playback URL builder")
var tvURLFactory = regexp.MustCompile(`\w+=new [\w$]+\(\w+,!0\);\s*\w+\.set\(["']alr["'],["']yes["']\);`)

// Share only immutable programs. Never cache a VM, visitor or media URL.
var tvProgramCache struct {
	sync.Mutex
	hash    [sha256.Size]byte
	program *goja.Program
}

func cachedTVPlayer(src []byte) (*goja.Program, error) {
	hash := sha256.Sum256(src)
	tvProgramCache.Lock()
	defer tvProgramCache.Unlock()
	if tvProgramCache.hash == hash && tvProgramCache.program != nil {
		return tvProgramCache.program, nil
	}
	program, err := compileTVPlayer(src)
	if err == nil {
		tvProgramCache.hash = hash
		tvProgramCache.program = program
	}
	return program, err
}

// Compile the player's URL builder without starting the TV application.
// Keep declarations and prototype initialization inside the original closure.
func compileTVPlayer(src []byte) (*goja.Program, error) {
	program, err := parser.ParseFile(nil, "player.js", src, 0, parser.WithDisableSourceMaps)
	if err != nil || len(program.Body) != 1 {
		return nil, errTVPlayer
	}
	stmt, ok := program.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, errTVPlayer
	}
	call, ok := stmt.Expression.(*ast.CallExpression)
	if !ok {
		return nil, errTVPlayer
	}
	dot, ok := call.Callee.(*ast.DotExpression)
	if !ok || dot.Identifier.Name != "call" {
		return nil, errTVPlayer
	}
	wrapper, ok := dot.Left.(*ast.FunctionLiteral)
	if !ok {
		return nil, errTVPlayer
	}
	var factory *ast.Identifier
	inherit := map[string]bool{}
	body := wrapper.Body.List[:0]
	for _, statement := range wrapper.Body.List {
		switch s := statement.(type) {
		case *ast.FunctionDeclaration:
			fn := s.Function
			if strings.Contains(fn.Source, ".prototype=") {
				inherit[fn.Name.Name.String()] = true
			}
			if tvURLFactory.MatchString(fn.Source) {
				if factory != nil {
					return nil, errTVPlayer
				}
				factory = fn.Name
			}
		case *ast.ExpressionStatement:
			switch exp := s.Expression.(type) {
			case *ast.AssignExpression, *ast.StringLiteral:
			case *ast.CallExpression:
				id, ok := exp.Callee.(*ast.Identifier)
				if !ok || !inherit[id.Name.String()] {
					continue
				}
			default:
				continue
			}
		}
		body = append(body, statement)
	}
	if factory == nil {
		return nil, errTVPlayer
	}
	wrapper.Body.List = append(body, &ast.ReturnStatement{Return: wrapper.Body.RightBrace, Argument: factory})
	return goja.CompileAST(program, false)
}

func runTVPlayer(ctx context.Context, program *goja.Program, input string) (string, error) {
	vm := goja.New()
	vm.SetMaxCallStackSize(1024)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { vm.Interrupt("TV player timeout") })
	defer stop()
	_, err := vm.RunString(`var window=this,self=this,document={},navigator={},XMLHttpRequest=function(){},location={href:"https://www.youtube.com/tv",origin:"https://www.youtube.com",protocol:"https:",host:"www.youtube.com",hostname:"www.youtube.com",pathname:"/tv",search:"",hash:"",port:""};document.location=location;`)
	if err != nil {
		return "", err
	}
	value, err := vm.RunProgram(program)
	if err != nil {
		return "", err
	}
	if err = vm.Set("makeURL", value); err != nil {
		return "", err
	}
	if err = vm.Set("inputN", input); err != nil {
		return "", err
	}
	out, err := vm.RunString(`(function(){
 const url=makeURL("https://www.youtube.com/tv","s");
 url.set("n",inputN);
 for (const key of Object.getOwnPropertyNames(Object.getPrototypeOf(url))){
 if (["constructor","get","set","clone"].includes(key)) continue;
 url[key]();
 break;
 }
 return url.get("n");
 })()`)
	if err != nil {
		return "", err
	}
	valueString, ok := out.(goja.String)
	if !ok || valueString.Length() > 512 {
		return "", errTVPlayer
	}
	result := valueString.String()
	if result == "" || result == input || len(result) > 512 {
		return "", errTVPlayer
	}
	return result, nil
}
