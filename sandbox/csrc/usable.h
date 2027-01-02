/*
 * Размер выделенного блока: то же число, что malloc_usable_size, но без вызова
 * libc. Аллокатору и QuickJS оно нужно на каждом выделении и освобождении.
 *
 * Читает заголовок блока dlmalloc из wasi-libc: слово перед блоком — его длина
 * вместе с заголовком, младшие три бита — признаки. Версия libc закреплена в
 * scripts/build-wasm.sh, совпадение с malloc_usable_size проверяет
 * TestUsableSizeMatchesLibc.
 */
#include <stddef.h>
#include <stdint.h>

static inline size_t sandbox_usable_size(const void *ptr)
{
    /* Иначе clang видит чтение до начала объекта от malloc и вправе считать
     * его неопределённым. */
    __asm__("" : "+r"(ptr));
    return (((const uint32_t *)ptr)[-1] & ~7u) - sizeof(uint32_t);
}
