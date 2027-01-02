/*
 * Песочница для коротких недоверенных скриптов: QuickJS-ng без quickjs-libc.
 *
 * Модуль собирается как WASI reactor. Наружу торчат только функции ниже
 * (sb_*), внутрь — импорты модуля "sandbox". Каждый запуск создаёт свой
 * JSRuntime и JSContext и освобождает их в конце, поэтому экземпляр wasm
 * можно переиспользовать: состояние скрипта между запусками не переживает.
 *
 * Модулей qjs:std, qjs:os, qjs:bjson, загрузчика модулей, таймеров, файлов
 * и сети здесь нет: контекст собирается из встроенных объектов языка вручную.
 */
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <malloc.h>

#include "quickjs.h"
#include "usable.h"

#define IMPORT(name) __attribute__((import_module("sandbox"), import_name(name)))
#define EXPORT(name) __attribute__((export_name(name)))

/* Хост решает, прервать ли скрипт: истёк срок или отменён контекст. */
IMPORT("interrupt") extern int32_t host_interrupt(void);
/* Скрипт загружен из байткода: хост списывает с запуска его компиляцию, если
 * она была. Истёк ли после этого срок, покажет ближайший опрос. */
IMPORT("bytecode_loaded") extern void host_bytecode_loaded(void);
/*
 * Вызов тула хоста. Возвращает код (BRIDGE_*) и длину ответа в *out_len;
 * сам ответ (JSON результата или текст ошибки) забирается host_take.
 */
IMPORT("call") extern int32_t host_call(const char *name, uint32_t name_len,
                                        const char *args, uint32_t args_len,
                                        uint32_t *out_len);
IMPORT("take") extern void host_take(char *dst);
/* Выдача данных хосту: результат, текст ошибки, стек, строка лога. */
IMPORT("output") extern void host_output(int32_t kind, const char *ptr, uint32_t len);

enum {
    OUT_RESULT = 0,
    OUT_ERROR = 1,
    OUT_STACK = 2,
    OUT_LOG = 3,
};

enum {
    BRIDGE_OK = 0,
    BRIDGE_HOST_ERROR = 1, /* исключение хоста: превращается в исключение JS */
    BRIDGE_ABORT = 2,      /* обрыв (предел моста или решение хоста): без права перехвата */
};

/* Итог sb_run. Значения — часть ABI, их же знает Go-обвязка. */
enum {
    ST_OK = 0,
    ST_SYNTAX = 1,
    ST_SCRIPT = 2,
    ST_INTERRUPTED = 3,
    ST_MEMORY = 4,
    ST_STACK = 5,
    ST_ABORTED = 6,
    ST_INTERNAL = 7,
};

/* Учёт памяти одного запуска. Лимит проверяется здесь, а не в QuickJS:
 * так мы знаем, что отказ был именно по памяти. */
typedef struct {
    size_t used;
    size_t peak;
    size_t limit;
    int oom;
    int aborted;
    int timed_out;
    int teardown; /* построение контекста или освобождение рантайма: без пределов */
    int from_bytecode; /* скрипт загружен из байткода, а не скомпилирован */
    uint32_t allocs_since_poll;
    uint32_t alloc_polls; /* сколько раз аллокатор спрашивал хост о сроке */
    size_t bytes_since_poll;
    size_t native_call_bytes; /* сумма кучи по вызовам функций на C после опроса */
    uint64_t rng;
    JSRuntime *rt; /* чей кэш сбрасывать у предела памяти */
} RunState;

static RunState st;

/* Профилировщик (profile.h): флаг такта и отсчёт в конце этапа вне JS. */
extern volatile uint32_t sandbox_prof_tick;
void sandbox_prof_phase(const char *name);

/*
 * Обработчик прерываний QuickJS зовётся только из интерпретатора и движка
 * регулярных выражений. Встроенные функции на C (JSON.stringify, join,
 * replace над большими строками) работают без него и могут идти секундами.
 * Почти все они выделяют память, поэтому срок проверяется ещё и здесь:
 * раз в ALLOC_POLL_COUNT выделений или ALLOC_POLL_BYTES байт.
 *
 * После истечения срока отказываем только крупным выделениям (от
 * REFUSE_MIN_BYTES): так рвутся растущие буферы долгих встроенных функций,
 * а QuickJS разворачивает стек как при нехватке памяти. Мелкие выделения не
 * отказываем: часть путей QuickJS при отказе мелкого выделения теряет
 * объекты (замер: до 36 КБ неосвобождённого рантайма примерно в каждом
 * шестом запуске), а дальше скрипт всё равно остановит обработчик прерываний.
 */
#define ALLOC_POLL_COUNT 256
#define ALLOC_POLL_BYTES (1u << 20)
#define REFUSE_MIN_BYTES 4096

static int deadline_refuses(size_t size)
{
    if (st.teardown)
        return 0;
    if (!st.timed_out) {
        st.allocs_since_poll++;
        st.bytes_since_poll += size;
        if (st.allocs_since_poll < ALLOC_POLL_COUNT && st.bytes_since_poll < ALLOC_POLL_BYTES)
            return 0;
        st.allocs_since_poll = 0;
        st.bytes_since_poll = 0;
        st.alloc_polls++;
        if (host_interrupt())
            st.timed_out = 1;
    }
    return st.timed_out && size >= REFUSE_MIN_BYTES;
}

static void account(size_t add, size_t sub)
{
    st.used = st.used + add - sub;
    if (st.used > st.peak)
        st.peak = st.used;
}

/* Кэш скомпилированных регулярок в quickjs.c: это память движка, и скрипт не
 * должен из-за неё упереться в предел. */
bool sandbox_regexp_cache_drop(JSRuntime *rt);
extern uint32_t sandbox_regexp_compiles;

static int drop_caches(void)
{
    return st.rt && sandbox_regexp_cache_drop(st.rt);
}

static int exceeds(size_t add, size_t sub)
{
    /* Без переполнения: add бывает SIZE_MAX (переполненный размер массива). */
    return add > st.limit || st.used - sub > st.limit - add;
}

static int over_limit(size_t add, size_t sub)
{
    if (st.limit == 0 || st.teardown || !exceeds(add, sub))
        return 0;
    return !drop_caches() || exceeds(add, sub);
}

/* Можно ли занять size байт под кэш, не приближая скрипт к пределу. */
#define CACHE_MEMORY_SLACK (64u << 10)
bool sandbox_memory_spare(size_t size)
{
    return st.limit == 0 || !exceeds(size + CACHE_MEMORY_SLACK, 0);
}

/* Предел шагов обхода списков сборщика в quickjs.c. Каждый объект
 * сборщика — отдельное выделение не меньше 16 байт, поэтому объектов
 * меньше used / 8; запас — на объекты вне учёта. */
size_t sandbox_gc_walk_limit(void)
{
    return st.used / 8 + 1024;
}

static void *sb_js_malloc(void *opaque, size_t size)
{
    if (deadline_refuses(size))
        return NULL;
    if (over_limit(size, 0)) {
        st.oom = 1;
        return NULL;
    }
    void *p = malloc(size);
    if (!p && drop_caches())
        p = malloc(size);
    if (!p) {
        st.oom = 1;
        return NULL;
    }
    account(sandbox_usable_size(p), 0);
    return p;
}

static void *sb_js_calloc(void *opaque, size_t count, size_t size)
{
    if (size != 0 && count > SIZE_MAX / size) {
        st.oom = 1;
        return NULL;
    }
    if (deadline_refuses(count * size))
        return NULL;
    if (over_limit(count * size, 0)) {
        st.oom = 1;
        return NULL;
    }
    void *p = calloc(count, size);
    if (!p && drop_caches())
        p = calloc(count, size);
    if (!p) {
        st.oom = 1;
        return NULL;
    }
    account(sandbox_usable_size(p), 0);
    return p;
}

static void sb_js_free(void *opaque, void *ptr)
{
    if (!ptr)
        return;
    account(0, sandbox_usable_size(ptr));
    free(ptr);
}

static void *sb_js_realloc(void *opaque, void *ptr, size_t size)
{
    size_t old = ptr ? sandbox_usable_size(ptr) : 0;
    if (size > old && deadline_refuses(size))
        return NULL;
    if (size > old && over_limit(size, old)) {
        st.oom = 1;
        return NULL;
    }
    void *p = realloc(ptr, size);
    if (!p && size != 0 && drop_caches())
        p = realloc(ptr, size);
    if (!p && size != 0) {
        st.oom = 1;
        return NULL;
    }
    account(p ? sandbox_usable_size(p) : 0, old);
    return p;
}

static size_t sb_js_usable_size(const void *ptr)
{
    return sandbox_usable_size(ptr);
}

static const JSMallocFunctions sb_malloc_funcs = {
    sb_js_calloc, sb_js_malloc, sb_js_free, sb_js_realloc, sb_js_usable_size,
};

/* После отказа по памяти или по лимиту моста скрипт не должен продолжать:
 * прерывание в QuickJS не перехватывается try/catch. */
static int interrupt_handler(JSRuntime *rt, void *opaque)
{
    if (st.oom || st.aborted || st.timed_out)
        return 1;
    /* Флаг нужен хосту (sb_flags), чтобы не вернуть экземпляр в пул. */
    if (host_interrupt()) {
        st.timed_out = 1;
        return 1;
    }
    return 0;
}

/*
 * Опрашивать ли срок перед вызовом функции на C. Один вызов идёт без опроса
 * не дольше, чем обходит всю кучу (docs/sandbox-spec.md), поэтому вызовы между
 * опросами ограничены суммой кучи на их входе: при куче от NATIVE_CALL_BYTES
 * хост спрашивают перед каждым, при маленькой — раз в несколько вызовов. Вопрос
 * хосту стоит дороже, чем сама короткая функция.
 *
 * После отказа по памяти, обрыва или срока опрос обязателен: он прервёт скрипт,
 * и ни один вызов, в том числе тула, больше не исполнится.
 */
#define NATIVE_CALL_BYTES (4u << 20)

int sandbox_native_call_due(void)
{
    if (st.oom || st.aborted || st.timed_out)
        return 1;
    st.native_call_bytes += st.used;
    if (st.native_call_bytes < NATIVE_CALL_BYTES)
        return 0;
    st.native_call_bytes = 0;
    return 1;
}

/* xorshift64*: тот же генератор, что у QuickJS, но зерно задаёт хост. */
static JSValue js_math_random(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv)
{
    uint64_t x = st.rng;
    x ^= x >> 12;
    x ^= x << 25;
    x ^= x >> 27;
    st.rng = x;
    uint64_t v = (x * 0x2545F4914F6CDD1DULL) >> 11; /* 53 бита */
    return JS_NewFloat64(ctx, (double)v / (double)(1ULL << 53));
}

/* -1 — текст не получен, исключение ждёт вызывающего. Перекодировка в UTF-8
 * выделяет память, и отказать ей могут и предел, и вышедший срок. */
static int output_string(JSContext *ctx, int kind, JSValueConst v)
{
    size_t len;
    const char *s = JS_ToCStringLen(ctx, &len, v);
    if (!s)
        return -1;
    host_output(kind, s, (uint32_t)len);
    JS_FreeCString(ctx, s);
    return 0;
}

/* Журнал и текст ошибки: потерянная строка исхода не меняет, его решают флаги
 * песочницы. */
static void output_value_string(JSContext *ctx, int kind, JSValueConst v)
{
    if (output_string(ctx, kind, v) < 0)
        JS_FreeValue(ctx, JS_GetException(ctx));
}

/* console.log: строки как есть, остальное — JSON, иначе String(). */
static JSValue js_console_log(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv)
{
    JSValue parts = JS_NewArray(ctx);
    if (JS_IsException(parts))
        return parts;
    for (int i = 0; i < argc; i++) {
        JSValue s;
        if (JS_IsString(argv[i])) {
            s = JS_DupValue(ctx, argv[i]);
        } else {
            s = JS_JSONStringify(ctx, argv[i], JS_UNDEFINED, JS_UNDEFINED);
            if (JS_IsException(s)) {
                JS_FreeValue(ctx, JS_GetException(ctx));
                s = JS_UNDEFINED;
            }
            if (JS_IsUndefined(s))
                s = JS_ToString(ctx, argv[i]);
        }
        if (JS_IsException(s)) {
            JS_FreeValue(ctx, parts);
            return s;
        }
        if (JS_SetPropertyUint32(ctx, parts, (uint32_t)i, s) < 0) {
            JS_FreeValue(ctx, parts);
            return JS_EXCEPTION;
        }
    }
    JSValue join = JS_GetPropertyStr(ctx, parts, "join");
    JSValue sep = JS_NewString(ctx, " ");
    JSValue line = JS_Call(ctx, join, parts, 1, (JSValueConst *)&sep);
    JS_FreeValue(ctx, sep);
    JS_FreeValue(ctx, join);
    JS_FreeValue(ctx, parts);
    if (JS_IsException(line))
        return line;
    output_value_string(ctx, OUT_LOG, line);
    JS_FreeValue(ctx, line);
    return JS_UNDEFINED;
}

/* Ключи, которые дополнительное поле ошибки тула не задаёт: иначе оно
 * подменило бы стандартные свойства Error. Сравнение с длиной: ключ из JSON
 * может содержать нулевой байт. */
static int reserved_error_key(const char *key, size_t len)
{
    static const char *const reserved[] = {"message", "code", "name", "stack", "__proto__", "constructor"};
    for (size_t i = 0; i < sizeof(reserved) / sizeof(reserved[0]); i++) {
        if (strlen(reserved[i]) == len && memcmp(reserved[i], key, len) == 0)
            return 1;
    }
    return 0;
}

/* Ключ поля — идентификатор ASCII [A-Za-z_][A-Za-z0-9_]*. Так отсекаются
 * ключи-индексы (QuickJS перечисляет их раньше прочих и ломает порядок),
 * пустой ключ и прочие, которые скрипт не прочтёт через точку. */
static int identifier_key(const char *key, size_t len)
{
    if (len == 0)
        return 0;
    for (size_t i = 0; i < len; i++) {
        char c = key[i];
        int alpha = (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_';
        if (!alpha && (i == 0 || c < '0' || c > '9'))
            return 0;
    }
    return 1;
}

/* 1 — поле пропускается: ключ не идентификатор, зарезервирован или уже есть
 * у err вместе с цепочкой прототипов (toString, valueOf и прочие методы
 * Error.prototype и Object.prototype), иначе поле затенило бы их. -1 — исключение. */
static int skip_field_key(JSContext *ctx, JSValueConst err, JSAtom atom)
{
    size_t klen;
    const char *key = JS_AtomToCStringLen(ctx, &klen, atom);
    if (!key)
        return -1;
    int skip = !identifier_key(key, klen) || reserved_error_key(key, klen);
    JS_FreeCString(ctx, key);
    if (skip)
        return 1;
    return JS_HasProperty(ctx, err, atom);
}

/* Переносит собственные свойства fields в err перечисляемыми, в порядке
 * ключей, пропуская ключи по skip_field_key. Не объект — полей нет. */
static int define_extra_fields(JSContext *ctx, JSValueConst err, JSValueConst fields)
{
    if (!JS_IsObject(fields))
        return 0;
    JSPropertyEnum *tab;
    uint32_t n;
    if (JS_GetOwnPropertyNames(ctx, &tab, &n, fields, JS_GPN_STRING_MASK | JS_GPN_ENUM_ONLY) < 0)
        return -1;
    int ret = 0;
    for (uint32_t i = 0; i < n && ret == 0; i++) {
        int skip = skip_field_key(ctx, err, tab[i].atom);
        if (skip < 0) {
            ret = -1;
            break;
        }
        if (skip)
            continue;
        JSValue v = JS_GetProperty(ctx, fields, tab[i].atom);
        if (JS_IsException(v) || JS_DefinePropertyValue(ctx, err, tab[i].atom, v, JS_PROP_C_W_E) < 0)
            ret = -1;
    }
    JS_FreePropertyEnum(ctx, tab, n);
    return ret;
}

/* Ошибка тула приходит JSON-объектом {"message", "code", "fields"?}.
 * JS_ThrowPlainError форматирует текст в буфер на 256 байт и обрезает длинные
 * сообщения, поэтому Error собираем сами и переносим поля как есть. Все поля
 * перечисляемые, чтобы JSON.stringify(e) их показал: message, code, затем
 * fields. */
static JSValue throw_tool_error(JSContext *ctx, const char *json, size_t len)
{
    JSValue obj = JS_ParseJSON(ctx, json, len, "<tool error>");
    if (JS_IsException(obj))
        return obj;
    JSValue err = JS_NewError(ctx);
    if (JS_IsException(err)) {
        JS_FreeValue(ctx, obj);
        return err;
    }
    static const char *const fields[] = {"message", "code"};
    for (int i = 0; i < 2; i++) {
        JSValue v = JS_GetPropertyStr(ctx, obj, fields[i]);
        if (JS_IsException(v) || JS_DefinePropertyValueStr(ctx, err, fields[i], v, JS_PROP_C_W_E) < 0)
            goto fail;
    }
    JSValue extra = JS_GetPropertyStr(ctx, obj, "fields");
    if (JS_IsException(extra))
        goto fail;
    int rc = define_extra_fields(ctx, err, extra);
    JS_FreeValue(ctx, extra);
    if (rc < 0)
        goto fail;
    JS_FreeValue(ctx, obj);
    return JS_Throw(ctx, err);
fail:
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, err);
    return JS_EXCEPTION;
}

/* Итог по флагам песочницы; -1 — флагов нет, решает само исключение. */
static int status_from_flags(void)
{
    if (st.oom)
        return ST_MEMORY;
    if (st.aborted)
        return ST_ABORTED;
    if (st.timed_out)
        return ST_INTERRUPTED;
    return -1;
}

static JSValue throw_uncatchable(JSContext *ctx, const char *msg)
{
    JS_ThrowInternalError(ctx, "%s", msg);
    JSValue exc = JS_GetException(ctx);
    JS_SetUncatchableError(ctx, exc);
    return JS_Throw(ctx, exc);
}

/* Мост к тулам хоста: tools.<имя>(args) -> JSON.parse(host.call(имя, JSON.stringify(args))). */
static JSValue js_tool_call(JSContext *ctx, JSValueConst this_val, int argc, JSValueConst *argv,
                            int magic, JSValueConst *func_data)
{
    size_t name_len, args_len;
    const char *name = JS_ToCStringLen(ctx, &name_len, func_data[0]);
    if (!name)
        return JS_EXCEPTION;

    JSValue arg = argc > 0 ? argv[0] : JS_NULL;
    JSValue args_json = JS_JSONStringify(ctx, arg, JS_UNDEFINED, JS_UNDEFINED);
    if (JS_IsException(args_json)) {
        JS_FreeCString(ctx, name);
        return args_json;
    }
    if (JS_IsUndefined(args_json))
        args_json = JS_NewString(ctx, "null");
    const char *args = JS_ToCStringLen(ctx, &args_len, args_json);
    JS_FreeValue(ctx, args_json);
    if (!args) {
        JS_FreeCString(ctx, name);
        return JS_EXCEPTION;
    }

    /* Сериализация аргумента исполняет код скрипта (toJSON, геттеры, ловушки
     * Proxy), и отказ по памяти или срок он мог перехватить уже после опроса
     * перед вызовом моста. */
    if (status_from_flags() >= 0) {
        JS_FreeCString(ctx, name);
        JS_FreeCString(ctx, args);
        return throw_uncatchable(ctx, "interrupted");
    }

    uint32_t out_len = 0;
    int32_t code = host_call(name, (uint32_t)name_len, args, (uint32_t)args_len, &out_len);
    JS_FreeCString(ctx, name);
    JS_FreeCString(ctx, args);

    if (code != BRIDGE_OK && code != BRIDGE_HOST_ERROR) {
        /* Обрыв: флаг ставится до любых выделений, чтобы отказ по памяти или
         * сроку не подменил причину. Текст причины хранит хост. */
        st.aborted = 1;
        return throw_uncatchable(ctx, "aborted by host");
    }

    char *buf = js_malloc(ctx, (size_t)out_len + 1);
    if (!buf)
        return JS_EXCEPTION;
    host_take(buf);
    buf[out_len] = 0;

    JSValue ret = code == BRIDGE_OK
        ? JS_ParseJSON(ctx, buf, out_len, "<tool result>")
        : throw_tool_error(ctx, buf, out_len);
    js_free(ctx, buf);
    return ret;
}

static int set_global(JSContext *ctx, JSValueConst global, const char *name, JSValue v)
{
    if (JS_IsException(v))
        return -1;
    return JS_SetPropertyStr(ctx, global, name, v) < 0 ? -1 : 0;
}

/* tools — обычный объект с функцией на каждое имя, которое хост передал
 * через нулевые разделители. Незнакомое имя даёт обычный TypeError. */
static int install_tools(JSContext *ctx, JSValueConst global, const char *names, size_t len)
{
    JSValue tools = JS_NewObject(ctx);
    if (JS_IsException(tools))
        return -1;
    size_t i = 0;
    while (i < len) {
        size_t n = strnlen(names + i, len - i);
        if (n > 0) {
            JSValue name = JS_NewStringLen(ctx, names + i, n);
            JSValue fn = JS_NewCFunctionData(ctx, js_tool_call, 1, 0, 1, (JSValueConst *)&name);
            JS_FreeValue(ctx, name);
            if (JS_IsException(fn) ||
                JS_DefinePropertyValueStr(ctx, tools, names + i, fn, JS_PROP_ENUMERABLE) < 0) {
                JS_FreeValue(ctx, tools);
                return -1;
            }
        }
        i += n + 1;
    }
    if (JS_PreventExtensions(ctx, tools) < 0) {
        JS_FreeValue(ctx, tools);
        return -1;
    }
    return set_global(ctx, global, "tools", tools);
}

static int install_globals(JSContext *ctx, const char *input, size_t input_len,
                           const char *tools, size_t tools_len)
{
    JSValue global = JS_GetGlobalObject(ctx);
    int rc = -1;

    JSValue math = JS_GetPropertyStr(ctx, global, "Math");
    if (set_global(ctx, math, "random", JS_NewCFunction(ctx, js_math_random, "random", 0)) < 0) {
        JS_FreeValue(ctx, math);
        goto done;
    }
    JS_FreeValue(ctx, math);

    JSValue console = JS_NewObject(ctx);
    if (set_global(ctx, console, "log", JS_NewCFunction(ctx, js_console_log, "log", 1)) < 0 ||
        set_global(ctx, global, "console", console) < 0)
        goto done;

    JSValue in = input_len > 0 ? JS_ParseJSON(ctx, input, input_len, "<input>") : JS_NULL;
    if (set_global(ctx, global, "input", in) < 0)
        goto done;

    if (install_tools(ctx, global, tools, tools_len) < 0)
        goto done;
    rc = 0;
done:
    JS_FreeValue(ctx, global);
    return rc;
}

/* Контекст только со встроенными объектами языка. Нет Performance (настоящие
 * монотонные часы) и WeakRef/FinalizationRegistry (их поведение зависит от
 * момента сборки мусора и ломает детерминизм). */
static JSContext *new_context(JSRuntime *rt)
{
    JSContext *ctx = JS_NewContextRaw(rt);
    if (!ctx)
        return NULL;
    JS_AddIntrinsicBaseObjects(ctx);
    JS_AddIntrinsicDate(ctx);
    JS_AddIntrinsicEval(ctx);
    JS_AddIntrinsicRegExp(ctx);
    JS_AddIntrinsicJSON(ctx);
    JS_AddIntrinsicProxy(ctx);
    JS_AddIntrinsicMapSet(ctx);
    JS_AddIntrinsicTypedArrays(ctx);
    JS_AddIntrinsicPromise(ctx);
    JS_AddIntrinsicBigInt(ctx);
    return ctx;
}

static int is_stack_overflow(JSContext *ctx, JSValueConst exc)
{
    if (!JS_IsError(ctx, exc))
        return 0;
    JSValue msg = JS_GetPropertyStr(ctx, exc, "message");
    const char *s = JS_ToCString(ctx, msg);
    JS_FreeValue(ctx, msg);
    if (!s) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return 0;
    }
    int r = strcmp(s, "Maximum call stack size exceeded") == 0;
    JS_FreeCString(ctx, s);
    return r;
}

/* Классификация исключения. Флаги важнее текста исключения: скрипт мог
 * перехватить первое исключение и бросить своё. Текст и стек исключения
 * получаются вызовом кода скрипта (toString, геттеры), который тоже может
 * упереться в срок, поэтому флаги и срок проверяются ещё раз после них. */
static int report_exception(JSContext *ctx, int syntax)
{
    JSValue exc = JS_GetException(ctx);
    int status = status_from_flags();
    if (status < 0 && JS_IsUncatchableError(ctx, exc))
        status = ST_INTERRUPTED;
    if (status >= 0) {
        JS_FreeValue(ctx, exc);
        return status;
    }

    output_value_string(ctx, OUT_ERROR, exc);
    if (JS_IsError(ctx, exc)) {
        JSValue stack = JS_GetPropertyStr(ctx, exc, "stack");
        if (JS_IsException(stack))
            JS_FreeValue(ctx, JS_GetException(ctx));
        else if (JS_IsString(stack))
            output_value_string(ctx, OUT_STACK, stack);
        JS_FreeValue(ctx, stack);
    }
    if (syntax)
        status = ST_SYNTAX;
    else if (is_stack_overflow(ctx, exc))
        status = ST_STACK;
    else
        status = ST_SCRIPT;
    JS_FreeValue(ctx, exc);

    int late = status_from_flags();
    if (late >= 0)
        return late;
    if (host_interrupt())
        return ST_INTERRUPTED;
    return status;
}

/* Микрозадачи (then у промисов) выполняем до конца: таймеров нет, поэтому
 * очередь конечна, а бесконечную цепочку остановит прерывание. */
static int drain_jobs(JSRuntime *rt)
{
    JSContext *c;
    for (;;) {
        int r = JS_ExecutePendingJob(rt, &c);
        if (r <= 0)
            return r;
    }
}

static int finish_value(JSContext *ctx, JSValue v)
{
    /* Скрипт мог перехватить отказ по памяти или по мосту и успеть
     * вернуть значение до следующей проверки прерывания. */
    int flagged = status_from_flags();
    if (flagged >= 0) {
        JS_FreeValue(ctx, v);
        return flagged;
    }
    /* Срок мог истечь во время последней встроенной функции: не тратим
     * время на сериализацию результата. */
    if (host_interrupt()) {
        JS_FreeValue(ctx, v);
        return ST_INTERRUPTED;
    }
    if (JS_IsPromise(v)) {
        JSPromiseStateEnum ps = JS_PromiseState(ctx, v);
        if (ps == JS_PROMISE_REJECTED) {
            JSValue reason = JS_PromiseResult(ctx, v);
            JS_FreeValue(ctx, v);
            JS_Throw(ctx, reason);
            return report_exception(ctx, 0);
        }
        if (ps == JS_PROMISE_PENDING) {
            JS_FreeValue(ctx, v);
            JS_ThrowTypeError(ctx, "script result is a promise that never settles");
            return report_exception(ctx, 0);
        }
        JSValue res = JS_PromiseResult(ctx, v);
        JS_FreeValue(ctx, v);
        v = res;
    }
    JSValue json = JS_JSONStringify(ctx, v, JS_UNDEFINED, JS_UNDEFINED);
    JS_FreeValue(ctx, v);
    if (JS_IsException(json))
        return report_exception(ctx, 0);
    if (JS_IsUndefined(json)) {
        host_output(OUT_RESULT, "null", 4);
    } else if (output_string(ctx, OUT_RESULT, json) < 0) {
        JS_FreeValue(ctx, json);
        return report_exception(ctx, 0);
    }
    JS_FreeValue(ctx, json);
    /* Срок мог выйти и при удачной выдаче: мелким выделениям после него не
     * отказывают. */
    flagged = status_from_flags();
    return flagged >= 0 ? flagged : ST_OK;
}

static JSValue compile(JSContext *ctx, const char *src, size_t src_len)
{
    return JS_Eval(ctx, src, src_len, "<script>",
                   JS_EVAL_TYPE_GLOBAL | JS_EVAL_FLAG_COMPILE_ONLY);
}

/* Скомпилированный скрипт, снятый sb_serialize. grow — прирост памяти
 * рантайма, которого стоила бы компиляция текста. */
typedef struct {
    const uint8_t *buf;
    size_t len;
    size_t grow;
} Bytecode;

/* Запас к приросту: таблица атомов, выросшая от ключей input, при компиляции
 * удваивается, а распределитель округляет размеры. */
#define BYTECODE_MEMORY_SLACK (64u << 10)

/* Поместилась бы компиляция в предел с запасом. У самого предела исход
 * решает настоящая компиляция, а не оценка. */
static int compile_fits(size_t grow)
{
    size_t left = st.limit - st.used; /* st.used <= st.limit: проверено в sb_run */
    size_t slack = st.used / 2 + grow / 8 + BYTECODE_MEMORY_SLACK;
    return st.limit == 0 || (left > grow && left - grow > slack);
}

/* Скрипт из байткода, а без него — из текста. Ошибку компиляции всегда
 * сообщает JS_Eval: отказ чтения без флагов предела (стек) её не подменяет. */
static JSValue load(JSContext *ctx, const char *src, size_t src_len, Bytecode code)
{
    if (code.len == 0 || !compile_fits(code.grow))
        return compile(ctx, src, src_len);
    size_t compile_peak = st.used + code.grow;
    JSValue fn = JS_ReadObject(ctx, code.buf, code.len, JS_READ_OBJ_BYTECODE);
    if (JS_IsException(fn)) {
        if (status_from_flags() >= 0)
            return fn;
        JS_FreeValue(ctx, JS_GetException(ctx));
        return compile(ctx, src, src_len);
    }
    /* Расход памяти не зависит от того, нашёлся ли байткод. */
    if (st.peak < compile_peak)
        st.peak = compile_peak;
    st.from_bytecode = 1;
    host_bytecode_loaded();
    return fn;
}

static int run(JSContext *ctx, const char *src, size_t src_len, Bytecode code)
{
    JSValue fn = load(ctx, src, src_len, code);
    sandbox_prof_phase("(compile)");
    if (JS_IsException(fn))
        return report_exception(ctx, 1);
    JSValue v = JS_EvalFunction(ctx, fn);
    if (JS_IsException(v))
        return report_exception(ctx, 0);
    if (drain_jobs(JS_GetRuntime(ctx)) < 0) {
        JS_FreeValue(ctx, v);
        return report_exception(ctx, 0);
    }
    int status = finish_value(ctx, v);
    sandbox_prof_phase("(result)");
    return status;
}

EXPORT("sb_alloc") void *sb_alloc(uint32_t size)
{
    return malloc(size ? size : 1);
}

EXPORT("sb_free") void sb_free(void *p)
{
    free(p);
}

/* Пик памяти рантайма QuickJS за последний запуск, в байтах. */
EXPORT("sb_peak") uint64_t sb_peak(void)
{
    return st.peak;
}

/* Сколько раз за последний запуск аллокатор спрашивал хост о сроке
 * (для теста, что опрос в аллокаторе включён). */
EXPORT("sb_alloc_polls") uint32_t sb_alloc_polls(void)
{
    return st.alloc_polls;
}

static int usable_size_matches(const void *p)
{
    return p && sandbox_usable_size(p) == malloc_usable_size((void *)p);
}

/* 1 — размер блока из заголовка совпал с libc, в том числе после realloc (для
 * тестов). */
EXPORT("sb_check_usable_size") int32_t sb_check_usable_size(uint32_t size, uint32_t grown)
{
    void *p = malloc(size);
    int ok = usable_size_matches(p);
    void *q = realloc(p, grown);
    ok = ok && usable_size_matches(q);
    free(q ? q : p);
    return ok;
}

/* Флаги последнего запуска: 1 — отказ по памяти, 2 — обрыв, 4 — истёк срок.
 * Читает только глобальные поля, поэтому годится и после ловушки wasm. */
EXPORT("sb_flags") uint32_t sb_flags(void)
{
    return (st.oom ? 1u : 0) | (st.aborted ? 2u : 0) | (st.timed_out ? 4u : 0);
}

/* Сколько байт рантайма осталось неосвобождённым после последнего запуска
 * (для теста на утечки; должно быть 0). */
EXPORT("sb_leaked") uint64_t sb_leaked(void)
{
    return st.used;
}

/* Сколько шаблонов регулярок скомпилировал последний запуск (для тестов). */
EXPORT("sb_regexp_compiles") uint32_t sb_regexp_compiles(void)
{
    return sandbox_regexp_compiles;
}

/* 1 — последний запуск загрузил скрипт из байткода (для тестов). */
EXPORT("sb_from_bytecode") uint32_t sb_from_bytecode(void)
{
    return st.from_bytecode;
}

/*
 * Компиляция скрипта для кэша байткода. JS_ReadObject верит байтам на слово,
 * поэтому хост зовёт sb_compile и sb_serialize только на новом экземпляре,
 * который после них закрывает: код скрипта здесь не исполняется, а input и
 * tools сюда не попадают. Рантайм живёт до закрытия экземпляра.
 */
static struct {
    JSContext *ctx;
    JSValue fn;
    uint8_t *buf;
    size_t len;
    size_t grow;
} compiled;

/* Запас стека: компиляция в sb_run начинается в других кадрах C, и текст,
 * который едва прошёл здесь, мог бы не пройти там. */
#define COMPILE_STACK_MARGIN 4096

/* 1 — скрипт скомпилирован. Причину отказа хост не узнаёт: её сообщит
 * обычный запуск по тексту. */
EXPORT("sb_compile") int32_t sb_compile(const char *src, uint32_t src_len,
                                        uint64_t mem_limit, uint32_t stack_size)
{
    memset(&st, 0, sizeof(st));
    st.teardown = 1;
    JSRuntime *rt = JS_NewRuntime2(&sb_malloc_funcs, NULL);
    if (!rt)
        return 0;
    JS_UpdateStackTop(rt);
    JS_SetMaxStackSize(rt, stack_size - COMPILE_STACK_MARGIN);
    JS_SetInterruptHandler(rt, interrupt_handler, NULL);
    JSContext *ctx = new_context(rt);
    if (!ctx)
        return 0;
    st.teardown = 0;
    st.limit = mem_limit;
    size_t base = st.peak = st.used;
    compiled.fn = compile(ctx, src, src_len);
    if (JS_IsException(compiled.fn) || status_from_flags() >= 0)
        return 0;
    compiled.grow = st.peak - base;
    compiled.ctx = ctx;
    return 1;
}

/* Байткод последнего sb_compile; 0 — снять не удалось. Без срока и предела:
 * работа линейна по размеру уже скомпилированного. */
EXPORT("sb_serialize") uint32_t sb_serialize(void)
{
    JSContext *ctx = compiled.ctx;
    if (!ctx)
        return 0;
    JS_UpdateStackTop(JS_GetRuntime(ctx));
    st.teardown = 1;
    compiled.buf = JS_WriteObject(ctx, &compiled.len, compiled.fn, JS_WRITE_OBJ_BYTECODE);
    /* JS_WriteObject замечает не каждый отказ выделения и может вернуть
     * усечённый поток: отказ виден только по флагу аллокатора. */
    if (!compiled.buf || status_from_flags() >= 0)
        return 0;

    /* Поток обязан читаться. Загрузка дороже компиляции не ожидается, но
     * предел памяти запуска считается по большему из двух. */
    JS_FreeValue(ctx, compiled.fn);
    size_t before = st.used;
    st.peak = before;
    compiled.fn = JS_ReadObject(ctx, compiled.buf, compiled.len, JS_READ_OBJ_BYTECODE);
    if (JS_IsException(compiled.fn) || status_from_flags() >= 0)
        return 0;
    if (compiled.grow < st.peak - before)
        compiled.grow = st.peak - before;
    return (uint32_t)compiled.len;
}

EXPORT("sb_bytecode") const uint8_t *sb_bytecode(void)
{
    return compiled.buf;
}

/* Прирост памяти рантайма при компиляции: его sb_run засчитывает запуску. */
EXPORT("sb_bytecode_grow") uint32_t sb_bytecode_grow(void)
{
    return (uint32_t)compiled.grow;
}

/* Адрес флага такта: хост пишет в него 1, пока идёт sb_run. */
EXPORT("sb_profile_tick") volatile uint32_t *sb_profile_tick(void)
{
    return &sandbox_prof_tick;
}

/*
 * Один запуск скрипта. Все буферы принадлежат хосту (выделены sb_alloc).
 * src и input должны заканчиваться нулевым байтом за пределами длины
 * (src[src_len] == 0): этого требуют JS_Eval и JS_ParseJSON.
 * tools — имена тулов, каждое заканчивается нулевым байтом.
 * code — байткод этого же src от sb_serialize (code_len == 0 — его нет),
 * code_grow — его sb_bytecode_grow.
 */
EXPORT("sb_run") int32_t sb_run(const char *src, uint32_t src_len,
                                const char *input, uint32_t input_len,
                                const char *tools, uint32_t tools_len,
                                const uint8_t *code, uint32_t code_len, uint32_t code_grow,
                                uint64_t mem_limit, uint32_t stack_size, uint64_t seed)
{
    memset(&st, 0, sizeof(st));
    sandbox_regexp_compiles = 0;
    st.rng = seed ? seed : 0x9E3779B97F4A7C15ULL;
    /* Рантайм и контекст строятся без предела памяти и без опроса срока:
     * JS_AddIntrinsic* не сообщают об отказе выделения и оставили бы
     * недостроенный контекст, а отказ в JS_NewContextRaw портил список
     * сборщика. Предел сверяется после построения. */
    st.teardown = 1;

    JSRuntime *rt = JS_NewRuntime2(&sb_malloc_funcs, NULL);
    if (!rt)
        return st.timed_out ? ST_INTERRUPTED : ST_MEMORY;
    st.rt = rt;
    JS_UpdateStackTop(rt);
    JS_SetMaxStackSize(rt, stack_size);
    JS_SetInterruptHandler(rt, interrupt_handler, NULL);

    int status;
    JSContext *ctx = new_context(rt);
    sandbox_prof_phase("(context)");
    st.teardown = 0;
    st.limit = mem_limit;
    if (ctx && st.limit && st.used > st.limit) {
        st.oom = 1;
        status = ST_MEMORY;
    } else if (!ctx) {
        status = st.timed_out ? ST_INTERRUPTED : st.oom ? ST_MEMORY : ST_INTERNAL;
    } else if (install_globals(ctx, input, input_len, tools, tools_len) < 0) {
        status = report_exception(ctx, 0);
        if (status == ST_SCRIPT)
            status = ST_INTERNAL;
    } else {
        sandbox_prof_phase("(input)");
        status = run(ctx, src, src_len, (Bytecode){code, code_len, code_grow});
    }
    /* Освобождение рантайма не ограничиваем ни сроком, ни пределом. */
    st.teardown = 1;
    if (ctx)
        JS_FreeContext(ctx);
    st.rt = NULL;
    JS_FreeRuntime(rt);
    sandbox_prof_phase("(teardown)");
    return status;
}
