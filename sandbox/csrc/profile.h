/*
 * Сэмплирующий профилировщик (docs/sandbox-profiler.md). Включается в конец
 * quickjs.c: ему нужны кадры и таблицы строк.
 *
 * Хост раз в ~50 мкс пишет 1 в sandbox_prof_tick из другого потока. Гость
 * смотрит на флаг на границах отрезков: вход и выход функции JS или C, переход
 * в байткоде. Поднятый флаг значит, что такт пришёлся на отрезок, который
 * сейчас кончается, — ему время и приписывается, сколько бы он ни шёл. Без
 * профиля флаг всегда 0, и цена — чтение одного слова.
 *
 * Здесь нельзя выделять память через js_malloc и тратить счётчик опросов:
 * запуск с профилем должен вести себя так же, как без него.
 */
__attribute__((import_module("sandbox"), import_name("profile")))
extern void sandbox_host_profile(const uint8_t *ptr, uint32_t len);

volatile uint32_t sandbox_prof_tick;

/* Предел глубины стека в отсчёте; внешние кадры сверх него отбрасываются. */
#define SANDBOX_PROF_MAX_FRAMES 64
#define SANDBOX_PROF_NAME_SIZE 64

/* Кадр, как его читает Go (profile.go): поля little-endian подряд. line и col —
 * место в функции, func_line и func_col — её начало; у функции на C нули. */
typedef struct {
    uint32_t line, col, func_line, func_col;
    char name[SANDBOX_PROF_NAME_SIZE]; /* UTF-8 с нулевым байтом в конце */
} SandboxProfFrame;

static SandboxProfFrame sandbox_prof_frames[SANDBOX_PROF_MAX_FRAMES];

/* Имя — собственное свойство name функции, без геттеров и выделений: у стрелки
 * из const f = () => ... имя есть только там, а не в байткоде. */
static void sandbox_prof_name(JSObject *p, char *buf)
{
    JSProperty *pr;
    JSShapeProperty *prs = find_own_property(&pr, p, JS_ATOM_name);
    if (!prs || (prs->flags & JS_PROP_TMASK) != JS_PROP_NORMAL ||
        JS_VALUE_GET_TAG(pr->u.value) != JS_TAG_STRING)
        return;
    JSString *s = JS_VALUE_GET_STRING(pr->u.value);
    if (s->is_wide_char)
        utf8_encode_buf16(buf, SANDBOX_PROF_NAME_SIZE, str16(s), s->len);
    else
        utf8_encode_buf8(buf, SANDBOX_PROF_NAME_SIZE, str8(s), s->len);
}

/* pc — место в верхнем кадре (сразу за байтом опкода), если это байткод. У
 * остальных кадров место — cur_pc: его ставит опкод вызова. */
no_inline void sandbox_prof_sample(JSRuntime *rt, const uint8_t *pc)
{
    uint32_t n = 0;
    JSStackFrame *sf;

    sandbox_prof_tick = 0;
    for (sf = rt->current_stack_frame; sf && n < SANDBOX_PROF_MAX_FRAMES; sf = sf->prev_frame) {
        SandboxProfFrame *f = &sandbox_prof_frames[n++];
        const uint8_t *at = pc ? pc : sf->cur_pc;
        pc = NULL;
        memset(f, 0, sizeof(*f)); /* хост сравнивает отсчёты побайтово */
        if (JS_VALUE_GET_TAG(sf->cur_func) != JS_TAG_OBJECT)
            continue;
        JSObject *p = JS_VALUE_GET_OBJ(sf->cur_func);
        sandbox_prof_name(p, f->name);
        if (!js_class_has_bytecode(p->class_id))
            continue;
        JSFunctionBytecode *b = p->u.func.function_bytecode;
        int line = b->line_num, col = b->col_num;
        if (at) {
            /* find_line_num списывает тики за просмотр таблицы. */
            int counter = b->realm->interrupt_counter;
            line = find_line_num(b->realm, b, at - b->byte_code_buf - 1, &col);
            b->realm->interrupt_counter = counter;
        }
        f->line = line;
        f->col = col;
        f->func_line = b->line_num;
        f->func_col = b->col_num;
    }
    sandbox_host_profile((const uint8_t *)sandbox_prof_frames, n * sizeof(SandboxProfFrame));
}

/* Время вне кадров JS: построение контекста, разбор, сериализация. Зовёт
 * sandbox.c в конце каждого этапа. */
void sandbox_prof_phase(const char *name)
{
    if (likely(!sandbox_prof_tick))
        return;
    sandbox_prof_tick = 0;
    SandboxProfFrame *f = &sandbox_prof_frames[0];
    memset(f, 0, sizeof(*f));
    snprintf(f->name, sizeof(f->name), "%s", name);
    sandbox_host_profile((const uint8_t *)f, sizeof(*f));
}
