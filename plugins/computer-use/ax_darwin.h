#include <stdbool.h>
#include <stdint.h>

typedef uintptr_t UCRef;

enum UCAttribute { UCIdentifier, UCRole, UCSubrole, UCTitle, UCDescription, UCValue, UCDOMIdentifier };

bool uc_trusted(void);
int uc_find_app(const char *bundle, UCRef *root, int *pid);
int uc_windows(UCRef app, UCRef *windows);
int uc_children(UCRef element, UCRef *children);
int uc_count(UCRef array);
UCRef uc_at(UCRef array, int index);
UCRef uc_retain(UCRef value);
void uc_release(UCRef value);
bool uc_owned_by(UCRef element, int pid);
char *uc_string(UCRef element, enum UCAttribute attribute, int *status);
int uc_click(UCRef element);
int uc_type(UCRef element, const char *text);
