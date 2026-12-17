package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
)

// ClassMetadata extracts binary class name, structural+annotation fingerprint
// (resolved through the constant pool so constant-pool index shifts on method-body edits
// never trigger false restarts), and Spring/MyBatis component markers.
type ClassMetadata struct {
	ClassName        string
	ContentHash      string
	StructuralHash   string // Class schema + annotations
	AnnotationHash   string // Runtime annotations + ConstantValue only (Spring/MyBatis metadata)
	IsComponentClass bool
}

var componentAnnotationDescriptors = []string{
	"Lorg/springframework/stereotype/Component;",
	"Lorg/springframework/stereotype/Service;",
	"Lorg/springframework/stereotype/Controller;",
	"Lorg/springframework/stereotype/Repository;",
	"Lorg/springframework/web/bind/annotation/RestController;",
	"Lorg/springframework/web/bind/annotation/ControllerAdvice;",
	"Lorg/springframework/web/bind/annotation/RestControllerAdvice;",
	"Lorg/springframework/context/annotation/Configuration;",
	"Lorg/apache/ibatis/annotations/Mapper;",
	"Lorg/aspectj/lang/annotation/Aspect;",
	"Ljakarta/inject/Named;",
	"Ljakarta/inject/Singleton;",
	"Ljakarta/persistence/Entity;",
	"Ljakarta/servlet/annotation/WebFilter;",
	"Ljakarta/servlet/annotation/WebServlet;",
	"Ljavax/inject/Named;",
	"Ljavax/inject/Singleton;",
	"Ljavax/persistence/Entity;",
	"Ljavax/servlet/annotation/WebFilter;",
	"Ljavax/servlet/annotation/WebServlet;",
}

type cpEntry struct {
	tag  byte
	str  string
	ref1 uint16
	ref2 uint16
	val  string
}

type binReader struct {
	b   []byte
	pos int
}

func (r *binReader) rem() int { return len(r.b) - r.pos }

func (r *binReader) u1() (byte, error) {
	if r.pos+1 > len(r.b) {
		return 0, fmt.Errorf("unexpected EOF reading u1")
	}
	v := r.b[r.pos]
	r.pos++
	return v, nil
}

func (r *binReader) u2() (uint16, error) {
	if r.pos+2 > len(r.b) {
		return 0, fmt.Errorf("unexpected EOF reading u2")
	}
	v := binary.BigEndian.Uint16(r.b[r.pos : r.pos+2])
	r.pos += 2
	return v, nil
}

func (r *binReader) u4() (uint32, error) {
	if r.pos+4 > len(r.b) {
		return 0, fmt.Errorf("unexpected EOF reading u4")
	}
	v := binary.BigEndian.Uint32(r.b[r.pos : r.pos+4])
	r.pos += 4
	return v, nil
}

func (r *binReader) bytes(n int) ([]byte, error) {
	if n < 0 || r.pos+n > len(r.b) {
		return nil, fmt.Errorf("unexpected EOF reading %d bytes", n)
	}
	s := r.b[r.pos : r.pos+n]
	r.pos += n
	return s, nil
}

func ParseClassMetadata(data []byte) (*ClassMetadata, error) {
	cHash := sha256.Sum256(data)
	contentHex := hex.EncodeToString(cHash[:])

	r := &binReader{b: data}
	magic, err := r.u4()
	if err != nil || magic != 0xCAFEBABE {
		return nil, fmt.Errorf("invalid class magic")
	}
	minor, err := r.u2()
	if err != nil {
		return nil, err
	}
	major, err := r.u2()
	if err != nil {
		return nil, err
	}

	cpCount, err := r.u2()
	if err != nil || cpCount == 0 {
		return nil, fmt.Errorf("invalid constant pool count")
	}
	cp := make([]cpEntry, cpCount)
	for i := uint16(1); i < cpCount; i++ {
		tag, err := r.u1()
		if err != nil {
			return nil, err
		}
		cp[i].tag = tag
		switch tag {
		case 1: // CONSTANT_Utf8
			ln, err := r.u2()
			if err != nil {
				return nil, err
			}
			bs, err := r.bytes(int(ln))
			if err != nil {
				return nil, err
			}
			cp[i].str = string(bs)
		case 3: // Integer
			v, err := r.u4()
			if err != nil {
				return nil, err
			}
			cp[i].val = fmt.Sprintf("I:%d", int32(v))
		case 4: // Float
			v, err := r.u4()
			if err != nil {
				return nil, err
			}
			cp[i].val = fmt.Sprintf("F:%g", math.Float32frombits(v))
		case 5: // Long
			hi, err := r.u4()
			if err != nil {
				return nil, err
			}
			lo, err := r.u4()
			if err != nil {
				return nil, err
			}
			v := (uint64(hi) << 32) | uint64(lo)
			cp[i].val = fmt.Sprintf("J:%d", int64(v))
			i++
		case 6: // Double
			hi, err := r.u4()
			if err != nil {
				return nil, err
			}
			lo, err := r.u4()
			if err != nil {
				return nil, err
			}
			v := (uint64(hi) << 32) | uint64(lo)
			cp[i].val = fmt.Sprintf("D:%g", math.Float64frombits(v))
			i++
		case 7, 8, 16, 19, 20: // Class, String, MethodType, Module, Package
			ref, err := r.u2()
			if err != nil {
				return nil, err
			}
			cp[i].ref1 = ref
		case 9, 10, 11, 12, 17, 18: // Fieldref, Methodref, InterfaceMethodref, NameAndType, Dynamic, InvokeDynamic
			ref1, err := r.u2()
			if err != nil {
				return nil, err
			}
			ref2, err := r.u2()
			if err != nil {
				return nil, err
			}
			cp[i].ref1 = ref1
			cp[i].ref2 = ref2
		case 15: // MethodHandle
			kind, err := r.u1()
			if err != nil {
				return nil, err
			}
			ref, err := r.u2()
			if err != nil {
				return nil, err
			}
			cp[i].ref1 = uint16(kind)
			cp[i].ref2 = ref
		default:
			return nil, fmt.Errorf("unknown constant pool tag %d", tag)
		}
	}

	var resolveCP func(idx uint16, depth int) string
	resolveCP = func(idx uint16, depth int) string {
		if idx == 0 || int(idx) >= len(cp) || depth > 6 {
			return ""
		}
		e := cp[idx]
		switch e.tag {
		case 1:
			return e.str
		case 3, 4, 5, 6:
			return e.val
		case 7:
			return resolveCP(e.ref1, depth+1)
		case 8:
			return "S:" + resolveCP(e.ref1, depth+1)
		case 12:
			return resolveCP(e.ref1, depth+1) + ":" + resolveCP(e.ref2, depth+1)
		case 9, 10, 11, 17, 18:
			return resolveCP(e.ref1, depth+1) + "." + resolveCP(e.ref2, depth+1)
		case 15:
			return fmt.Sprintf("MH:%d:%s", e.ref1, resolveCP(e.ref2, depth+1))
		case 16:
			return "MT:" + resolveCP(e.ref1, depth+1)
		default:
			return ""
		}
	}

	accessFlags, err := r.u2()
	if err != nil {
		return nil, err
	}
	thisClassIdx, err := r.u2()
	if err != nil {
		return nil, err
	}
	superClassIdx, err := r.u2()
	if err != nil {
		return nil, err
	}
	thisInternal := resolveCP(thisClassIdx, 0)
	superInternal := resolveCP(superClassIdx, 0)

	ifaceCount, err := r.u2()
	if err != nil {
		return nil, err
	}
	ifaces := make([]string, 0, ifaceCount)
	for i := uint16(0); i < ifaceCount; i++ {
		idx, err := r.u2()
		if err != nil {
			return nil, err
		}
		ifaces = append(ifaces, resolveCP(idx, 0))
	}
	sort.Strings(ifaces)

	isComponent := false
	checkAnnotationDesc := func(desc string) {
		for _, marker := range componentAnnotationDescriptors {
			if desc == marker {
				isComponent = true
				return
			}
		}
	}

	var parseElementValue func(ar *binReader) (string, error)
	var parseAnnotation func(ar *binReader) (string, error)

	parseAnnotation = func(ar *binReader) (string, error) {
		typeIdx, err := ar.u2()
		if err != nil {
			return "", err
		}
		typeDesc := resolveCP(typeIdx, 0)
		checkAnnotationDesc(typeDesc)
		numPairs, err := ar.u2()
		if err != nil {
			return "", err
		}
		pairs := make([]string, 0, numPairs)
		for i := uint16(0); i < numPairs; i++ {
			nameIdx, err := ar.u2()
			if err != nil {
				return "", err
			}
			valStr, err := parseElementValue(ar)
			if err != nil {
				return "", err
			}
			pairs = append(pairs, resolveCP(nameIdx, 0)+"="+valStr)
		}
		sort.Strings(pairs)
		return "@" + typeDesc + "(" + strings.Join(pairs, ",") + ")", nil
	}

	parseElementValue = func(ar *binReader) (string, error) {
		tag, err := ar.u1()
		if err != nil {
			return "", err
		}
		switch tag {
		case 'B', 'C', 'D', 'F', 'I', 'J', 'S', 'Z', 's':
			idx, err := ar.u2()
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%c:%s", tag, resolveCP(idx, 0)), nil
		case 'e':
			tIdx, err := ar.u2()
			if err != nil {
				return "", err
			}
			cIdx, err := ar.u2()
			if err != nil {
				return "", err
			}
			return "E:" + resolveCP(tIdx, 0) + "." + resolveCP(cIdx, 0), nil
		case 'c':
			cIdx, err := ar.u2()
			if err != nil {
				return "", err
			}
			return "C:" + resolveCP(cIdx, 0), nil
		case '@':
			return parseAnnotation(ar)
		case '[':
			n, err := ar.u2()
			if err != nil {
				return "", err
			}
			items := make([]string, 0, n)
			for i := uint16(0); i < n; i++ {
				it, err := parseElementValue(ar)
				if err != nil {
					return "", err
				}
				items = append(items, it)
			}
			return "[" + strings.Join(items, ",") + "]", nil
		default:
			return "", fmt.Errorf("unknown annotation element tag %c", tag)
		}
	}

	parseAnnotationsAttr := func(attrBytes []byte, isParam bool) string {
		ar := &binReader{b: attrBytes}
		if isParam {
			numParams, err := ar.u1()
			if err != nil {
				return hex.EncodeToString(attrBytes)
			}
			pList := make([]string, 0, numParams)
			for p := byte(0); p < numParams; p++ {
				n, err := ar.u2()
				if err != nil {
					return hex.EncodeToString(attrBytes)
				}
				anns := make([]string, 0, n)
				for i := uint16(0); i < n; i++ {
					a, err := parseAnnotation(ar)
					if err != nil {
						return hex.EncodeToString(attrBytes)
					}
					anns = append(anns, a)
				}
				sort.Strings(anns)
				pList = append(pList, strings.Join(anns, ";"))
			}
			return strings.Join(pList, "|")
		}
		n, err := ar.u2()
		if err != nil {
			return hex.EncodeToString(attrBytes)
		}
		anns := make([]string, 0, n)
		for i := uint16(0); i < n; i++ {
			a, err := parseAnnotation(ar)
			if err != nil {
				return hex.EncodeToString(attrBytes)
			}
			anns = append(anns, a)
		}
		sort.Strings(anns)
		return strings.Join(anns, ";")
	}

	annDigest := sha256.New()

	readStructuralAttrs := func(owner string) ([]string, error) {
		ac, err := r.u2()
		if err != nil {
			return nil, err
		}
		var out []string
		var annOnly []string
		for i := uint16(0); i < ac; i++ {
			nameIdx, err := r.u2()
			if err != nil {
				return nil, err
			}
			ln, err := r.u4()
			if err != nil {
				return nil, err
			}
			ab, err := r.bytes(int(ln))
			if err != nil {
				return nil, err
			}
			attrName := resolveCP(nameIdx, 0)
			switch attrName {
			case "Code", "LineNumberTable", "LocalVariableTable", "LocalVariableTypeTable",
				"StackMapTable", "SourceFile", "SourceDebugExtension", "BootstrapMethods",
				"InnerClasses", "EnclosingMethod", "MethodParameters", "NestHost", "NestMembers":
				continue
			case "ConstantValue":
				if len(ab) == 2 {
					idx := binary.BigEndian.Uint16(ab)
					v := attrName + "=" + resolveCP(idx, 0)
					out = append(out, v)
					annOnly = append(annOnly, v)
				}
			case "Signature":
				if len(ab) == 2 {
					idx := binary.BigEndian.Uint16(ab)
					out = append(out, attrName+"="+resolveCP(idx, 0))
				}
			case "Exceptions", "PermittedSubclasses":
				er := &binReader{b: ab}
				n, err := er.u2()
				if err == nil {
					var items []string
					for k := uint16(0); k < n; k++ {
						eIdx, err := er.u2()
						if err == nil {
							items = append(items, resolveCP(eIdx, 0))
						}
					}
					sort.Strings(items)
					out = append(out, attrName+"="+strings.Join(items, ","))
				}
			case "Record":
				// Java 16+ record components: capture resolved component names & descriptors
				rr := &binReader{b: ab}
				if n, err := rr.u2(); err == nil {
					var comps []string
					for k := uint16(0); k < n; k++ {
						cName, err1 := rr.u2()
						cDesc, err2 := rr.u2()
						cAc, err3 := rr.u2()
						if err1 != nil || err2 != nil || err3 != nil {
							break
						}
						for a := uint16(0); a < cAc; a++ {
							_, _ = rr.u2()
							aln, err := rr.u4()
							if err != nil {
								break
							}
							_, _ = rr.bytes(int(aln))
						}
						comps = append(comps, resolveCP(cName, 0)+":"+resolveCP(cDesc, 0))
					}
					out = append(out, "Record="+strings.Join(comps, ","))
				}
			case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
				v := attrName + "=" + parseAnnotationsAttr(ab, false)
				out = append(out, v)
				annOnly = append(annOnly, v)
			case "RuntimeVisibleParameterAnnotations", "RuntimeInvisibleParameterAnnotations":
				v := attrName + "=" + parseAnnotationsAttr(ab, true)
				out = append(out, v)
				annOnly = append(annOnly, v)
			case "AnnotationDefault":
				ar := &binReader{b: ab}
				var v string
				if parsed, err := parseElementValue(ar); err == nil {
					v = "AnnotationDefault=" + parsed
				} else {
					v = "AnnotationDefault=" + hex.EncodeToString(ab)
				}
				out = append(out, v)
				annOnly = append(annOnly, v)
			case "Deprecated", "Synthetic":
				out = append(out, attrName)
			}
		}
		sort.Strings(out)
		if len(annOnly) > 0 {
			sort.Strings(annOnly)
			fmt.Fprintf(annDigest, "%s:[%s]|", owner, strings.Join(annOnly, "&"))
		}
		return out, nil
	}

	fieldCount, err := r.u2()
	if err != nil {
		return nil, err
	}
	fields := make([]string, 0, fieldCount)
	for i := uint16(0); i < fieldCount; i++ {
		ff, err := r.u2()
		if err != nil {
			return nil, err
		}
		fn, err := r.u2()
		if err != nil {
			return nil, err
		}
		fd, err := r.u2()
		if err != nil {
			return nil, err
		}
		fName := resolveCP(fn, 0)
		fDesc := resolveCP(fd, 0)
		fAttrs, err := readStructuralAttrs("F:" + fName + ":" + fDesc)
		if err != nil {
			return nil, err
		}
		fields = append(fields, fmt.Sprintf("F:%04x:%s:%s:[%s]", ff, fName, fDesc, strings.Join(fAttrs, "&")))
	}
	sort.Strings(fields)

	methodCount, err := r.u2()
	if err != nil {
		return nil, err
	}
	methods := make([]string, 0, methodCount)
	for i := uint16(0); i < methodCount; i++ {
		mf, err := r.u2()
		if err != nil {
			return nil, err
		}
		mn, err := r.u2()
		if err != nil {
			return nil, err
		}
		md, err := r.u2()
		if err != nil {
			return nil, err
		}
		mName := resolveCP(mn, 0)
		mDesc := resolveCP(md, 0)
		mAttrs, err := readStructuralAttrs("M:" + mName + ":" + mDesc)
		if err != nil {
			return nil, err
		}
		methods = append(methods, fmt.Sprintf("M:%04x:%s:%s:[%s]", mf, mName, mDesc, strings.Join(mAttrs, "&")))
	}
	sort.Strings(methods)

	classAttrs, err := readStructuralAttrs("CLASS:" + thisInternal)
	if err != nil {
		return nil, err
	}

	sig := sha256.New()
	fmt.Fprintf(sig, "V:%d.%d|AF:%04x|THIS:%s|SUPER:%s|IF:%s|",
		major, minor, accessFlags, thisInternal, superInternal, strings.Join(ifaces, ","))
	fmt.Fprintf(sig, "CA:[%s]|", strings.Join(classAttrs, "&"))
	for _, f := range fields {
		sig.Write([]byte(f))
		sig.Write([]byte{'|'})
	}
	for _, m := range methods {
		sig.Write([]byte(m))
		sig.Write([]byte{'|'})
	}

	return &ClassMetadata{
		ClassName:        strings.ReplaceAll(thisInternal, "/", "."),
		ContentHash:      contentHex,
		StructuralHash:   hex.EncodeToString(sig.Sum(nil)),
		AnnotationHash:   hex.EncodeToString(annDigest.Sum(nil)),
		IsComponentClass: isComponent,
	}, nil
}
