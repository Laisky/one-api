import * as Yup from 'yup';

/** validationSchema checks the user form before submit using the create or edit rules. */
export const validationSchema = Yup.object().shape({
  is_edit: Yup.boolean(),
  username: Yup.string().required('用户名 不能为空'),
  display_name: Yup.string(),
  password: Yup.string().when('is_edit', {
    is: false,
    then: (schema) => schema.required('密码 不能为空'),
    otherwise: (schema) => schema
  }),
  group: Yup.string().when('is_edit', {
    is: false,
    then: (schema) => schema.required('用户组 不能为空'),
    otherwise: (schema) => schema
  }),
  quota: Yup.number().when('is_edit', {
    is: false,
    then: (schema) => schema.min(0, '额度 不能小于 0'),
    otherwise: (schema) => schema
  })
});
